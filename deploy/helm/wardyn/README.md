# Wardyn Helm Chart

This chart deploys `wardynd` (the control plane) to a Kubernetes cluster, connecting to a Postgres database for state persistence and audit logging.

## Quickstart

> [!NOTE]
> **Published automatically — but only for a released version.**
> CI ([.github/workflows/publish-image.yml](../../../.github/workflows/publish-image.yml)) builds and pushes `ghcr.io/cjohnstoniv/wardynd` after CI passes on `main` (`:latest`, `:sha-<commit>`); every `vX.Y.Z` release tag is [release.yml](../../../.github/workflows/release.yml)'s job (the bare semver — matching this chart's default `image.tag`, i.e. `Chart.yaml`'s own `appVersion`; see [RELEASING.md](../../../RELEASING.md)).

- The chart's defaults resolve to a real image once the version in `Chart.yaml`'s `appVersion` has actually been released; for an unreleased/main-tip build, override `image.tag` to `latest` or `sha-<commit>`.
- Building your own (below) is still useful for a fork, a private registry, or a local change CI has not published yet.
- A wrong or stale `image.*` still renders fine and then `ImagePullBackOff`s forever, so double-check it either way.

> [!NOTE]
> **Kubernetes data plane (`k8s.enabled`, v0.5+).**
> Off by default — this chart stands up `wardynd` on its own either way, but sandboxes need a runner substrate.
> Docker Compose (`deploy/compose/`) is still the primary local path; set `k8s.enabled=true` (see [Kubernetes runner substrate](#kubernetes-runner-substrate-k8senabled) below) to make wardynd create/manage sandboxes as pods in THIS cluster instead (`internal/runner/k8s`, a `-tags k8s` build).

- `make kind-quickstart` runs [`deploy/kind/quickstart.sh`](../../kind/quickstart.sh): one command, a throwaway [kind](https://kind.sigs.k8s.io/) cluster, and a real install of this chart with the Kubernetes runner substrate ON (sandboxes are pods in that cluster).
- It builds `wardynd`/`wardyn-proxy` locally, `kind load`s them, installs Calico pinned to exactly what CI's `conformance-k8s` job pins (the substrate refuses to boot on a CNI that doesn't enforce NetworkPolicy — this script never works around that refusal),
  - and prints the URL, admin token, and pod list once `/healthz` answers through the published NodePort:

```
$ make kind-quickstart
...
Wardyn is up.

  URL:    http://127.0.0.1:8080
  Token:  <printed>
  SSH:    ssh -p 2222 <run-id>@127.0.0.1   (docs/SSH.md)
```

- `make kind-down` deletes the cluster.
- It is demo-grade, not a production recipe (single-pod Postgres, no PVC, inline admin token) — read on for a real install.

## What it renders

- `helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version "$WARDYN_VERSION"` (plus the required auth flag from [Installation](#installation)) renders:
- **Deployment** (`wardynd`) — non-root (uid 65532), read-only root FS, all capabilities dropped, `RuntimeDefault` seccomp; liveness, startup and readiness probes on `/healthz`; `readinessProbe.path: /readyz` moves readiness to a Postgres ping.
  - A database outage that refuses connections leaves the pod in the Service, so the console can show its database banner; see [Installation](#installation). `WARDYN_PG_DSN` and `WARDYN_ADMIN_TOKEN` sourced from Secrets.
- **Service** (ClusterIP) fronting the HTTP port (API + UI + `/healthz`) and the `internal` port (`service.internalPort`, 8443: the proxy-facing TLS listener — see [Control-plane to proxy TLS](#control-plane-to-proxy-tls)),
  - plus an SSH port when `ssh.enabled` (same Service, no second object — see [Split SSH exposure](#split-ssh-exposure) to expose it differently)
  - and a UI port when `uiSandbox.enabled` (which must reach a DIFFERENT hostname — see [UI sandbox gateway](#ui-sandbox-gateway)).
- **ServiceAccount** (dedicated identity; token auto-mount off on the pod by default, so it also holds when you bring your own ServiceAccount — `k8s.enabled` requires flipping this to `true`, see below).
- **Secret** — only in the inline/demo modes (DSN and/or admin token, see below); skipped for whichever credential you supply as an external Secret.
- **NetworkPolicy** — default-deny ingress/egress (Wardyn's L0 egress posture), re-opening DNS, Postgres egress, HTTP (+ SSH and + the UI-sandbox gateway, when enabled) ingress from this namespace,
  - and (`k8s.enabled`) the `internal` TLS port, API-server egress, and an ingress peer for a separate `k8s.runsNamespace`.
- **Role/RoleBinding + ClusterRole/ClusterRoleBinding** (`k8s.enabled` only, unless `k8s.rbac.create=false`) — least-privilege RBAC for the k8s runner substrate; see [Kubernetes runner substrate](#kubernetes-runner-substrate-k8senabled).
- **Ingress** (`ingress.enabled` only) — fronts the console's HTTP port; see [Console Ingress](#console-ingress).
- **ConfigMap** (`defaultPolicy` only) — a baked default policy, mounted read-only; see [Default policy](#default-policy).
- **ConfigMap** (`kek.domains` only) — the key domains file, mounted read-only; see [Key domains](#key-domains).
- **ConfigMap** (`siteConfigSeed` only) — the network settings restored at boot, mounted read-only; see [Site-config seed](#site-config-seed).

## Prerequisites

**Helm 3, a NetworkPolicy-enforcing CNI, and Postgres 13+.** CI runs the chart on Kubernetes 1.31 and the latest kind image; it sets no `kubeVersion`. Everything else the control plane needs (ServiceAccount, namespaced RBAC, NetworkPolicies, Secrets wiring) is rendered by this chart. With `k8s.enabled` the chart renders two `ValidatingAdmissionPolicy` objects, so it needs Kubernetes 1.30+ serving `admissionregistration.k8s.io/v1` and refuses to render otherwise. An offline render (`helm template`) with no `--kube-version` is not refused: pass the cluster's version. In detail:

- **Helm 3**. Other Kubernetes versions are untested.
  - With `k8s.enabled`, exec and attach add an ephemeral container (`UpdateEphemeralContainers`), which is GA from 1.25.
- **A CNI that enforces NetworkPolicy** (Calico, Cilium, ...).
  - The chart renders portable `networking.k8s.io/v1` policies — no specific CNI required — but enforcement is load-bearing:
    - with `k8s.enabled`, a boot-time egress canary verifies it and refuses to start the substrate on a non-enforcing CNI
    - (kind's default kindnet is the classic case — the conformance CI lane pins kind + Calico; `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` downgrades the refusal to a loud warning).
  - A DIFFERENT knob, `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1`, never downgrades this enforcement refusal — it only acknowledges the SEPARATE trap below (an ambient default-deny already present in `k8s.runsNamespace`),
    - and only when the canary pod actually ran and could not connect.
- **Pod source addresses kept on pod-to-Service traffic** (no kube-proxy `masqueradeAll`): each run's agent reaches its proxy through a ClusterIP Service, and the proxy's NetworkPolicy admits only the agent pod's address. A masquerading cluster fails closed: no run can reach its proxy. The CNI must also apply NetworkPolicy after Service translation; Wardyn's conformance suite checks this on Calico.
- **Pod sysctls allowed in `k8s.runsNamespace`** (with `k8s.enabled`): each run's proxy pod sets `net.ipv4.ip_unprivileged_port_start=53`, a namespaced safe sysctl, to bind its DNS listener without a capability. A cluster whose admission forbids pod sysctls fails every run at proxy start.
- **Postgres 13+** (external or managed).
- A wardynd image:
  - the chart's default pulls the CI-published one for a released version (see the callout at the top), or **build and push your own** (see below) for a fork, a private registry, or an unreleased change.
  - Each release also publishes `ghcr.io/cjohnstoniv/wardynd-fips`, the same daemon built against a pinned Go cryptographic module snapshot:
      - set `image.repository` to it, give it non-age key custody: a key service (`kek.provider` `transit`, `azurekv` or `awskms`), alone or with store mode, and see [Secrets and keys](../../../docs/operations/secrets-and-keys.md) for what it does and does not claim.
- Optional: **RuntimeClasses** delivering gVisor/Kata isolation, pinned via `k8s.runtimeClasses.CC2`/`.CC3`, to advertise the stronger confinement tiers — CC1 works out of the box.
- An **OIDC issuer** for SSO and admin/member RBAC (see [Multi-user](#multi-user-adminmember-rbac)).

## Build and push wardynd

- CI publishes `ghcr.io/cjohnstoniv/wardynd` for you on `main` and release tags (see the callout above) — this section is only for a fork, a private registry, or a local/unreleased change.
- From the repo root, with `REGISTRY` set to a registry your cluster can pull from (`ghcr.io/<you>`, an ECR/GAR host, a local registry — anything):

```bash
REGISTRY=ghcr.io/<you>          # your registry, not this repo's
TAG=$(git describe --tags --always --dirty)

docker build -f deploy/compose/Dockerfile.wardynd -t "$REGISTRY/wardynd:$TAG" .
docker push "$REGISTRY/wardynd:$TAG"
```

- [`Dockerfile.wardynd`](../../compose/Dockerfile.wardynd) is the same build the compose stack uses — it builds wardynd with `-tags docker,k8s` (`GO_BUILD_TAGS`; `--build-arg GO_BUILD_TAGS=docker` is the docker-only override) onto `distroless:nonroot` (uid 65532), which is what this chart's `podSecurityContext` already assumes.
- **`k8s.enabled` also needs `wardyn-proxy` built and pushed** — the chart refuses to render without `k8s.proxyImage` set (see below), and the quickstart a few sections down assumes `$REGISTRY/wardyn-proxy:$TAG` already exists:

```bash
docker build -f deploy/compose/Dockerfile.proxy -t "$REGISTRY/wardyn-proxy:$TAG" .
docker push "$REGISTRY/wardyn-proxy:$TAG"
```

- If your registry is private, create a pull secret and pass it as `image.pullSecrets` (a list of `{name: ...}`):

```bash
kubectl create secret docker-registry regcred -n wardyn \
  --docker-server="$REGISTRY" --docker-username=<user> --docker-password=<token>
# ... then add: --set image.pullSecrets[0].name=regcred
```

## Installation

- The chart is published as an OCI artifact, so installing needs no clone.
- Pin the version — an unpinned OCI install silently follows the newest chart:

```bash
# The release GitHub marks Latest (a pre-release is never marked; set WARDYN_VERSION by hand for one).
# If there is none the lookup fails and the guard below refuses to install unpinned.
WARDYN_VERSION=$(curl -fsSL "https://api.github.com/repos/cjohnstoniv/wardyn/releases/latest" \
                 | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p' | head -1)
```

```bash
kubectl create namespace wardyn
kubectl create secret generic wardyn-auth -n wardyn \
  --from-literal=admin-token="$(openssl rand -hex 32)"

helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn \
  --version "${WARDYN_VERSION:?could not resolve a version — refusing an unpinned install}" \
  --namespace wardyn \
  --set auth.adminToken.secretRef.name=wardyn-auth \
  --set postgres.dsn.secretRef.name="" \
  --set postgres.dsn.value="postgres://wardyn:wardyn-dev@db:5432/wardyn?sslmode=disable"
```

- Demo-grade Postgres wiring (inline DSN, ephemeral age identity) — see "Database (DSN)" below for a persistent, production DSN with a wired age identity before using this beyond a laptop.
- The chart is cosign-signed by the same release workflow that signs the images; [`docs/VERIFY.md`](../../../docs/VERIFY.md) covers checking it.
- `oci://` is native Helm — no `helm repo add`.
- Installing from a clone (`./deploy/helm/wardyn`) still works and is what you want when developing the chart itself.
- Every example below uses the local path for that reason; swap in the `oci://` ref and `--version` to install a release.
- If you built your own image above, point `image.repository`/`image.tag` at what you just pushed (omit both to use the chart's defaults, which resolve for a released version — see the callout at the top):

```bash
kubectl create secret generic wardyn-auth -n wardyn \
  --from-literal=admin-token="$(openssl rand -hex 32)"

helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn \
  --version "${WARDYN_VERSION:?could not resolve a version — refusing an unpinned install}" \
  --namespace wardyn \
  --create-namespace \
  --set image.repository="$REGISTRY/wardynd" \
  --set image.tag="$TAG" \
  --set postgres.dsn.secretRef.name=wardyn-pg \
  --set secrets.ageKeyFromSecret=true \
  --set auth.adminToken.secretRef.name=wardyn-auth
```

- `wardyn-pg` here needs an `age-key` entry alongside `dsn` — see [Database (DSN)](#database-dsn--two-modes) below.
- **The chart refuses to render without this pairing**, because skipping it is not a trade-off:
  - the default age identity is ephemeral, regenerated every boot, so boot 2 cannot decrypt what boot 1 encrypted and the pod crash-loops on its SECOND restart with those rows unrecoverable.
- `--set secrets.allowEphemeralAgeKey=true` renders it anyway for a throwaway install.

- The image defaults `WARDYN_DEFAULT_POLICY=/examples/policies/default.json` (baked into `Dockerfile.wardynd` — images older than that fix crash-loop on boot with `open examples/policies/default.json: no such file or directory`; on one of those, add `--set env.WARDYN_DEFAULT_POLICY=/examples/policies/default.json`).
- To use a different bundled policy, set `env.WARDYN_DEFAULT_POLICY` to any file under `/examples/policies/` (`demo.json`, ...).
- To bake a cluster-specific policy into the chart instead — an alternative to picking among the image's bundled ones — see [Default policy](#default-policy).
- The shipped `default.json` sets `auto_stop_after_sec` to `3600`, so a deployment that uses it as its default policy stops idle runs after an hour, and member runs are clamped to that ceiling. See [Run lifetime](../../../docs/operations/run-lifetime.md#the-clocks-that-end-or-freeze-a-run) for the clamp, the attach keepalive and the other clocks.

> [!IMPORTANT]
> **Upgrade note — readiness reads `/healthz` by default.**
> `/healthz` answers while Postgres refuses connections, so the pod stays in its Service and the console stays up to show its database banner.
> To keep readiness on Postgres, set `readinessProbe.path: /readyz`. `helm upgrade --reuse-values` keeps the previous release's path.

`/readyz` exists from 0.6.0 on. With an `image.tag` pinned at or below `0.5.0`, a probe set to it 404s forever, the pod never becomes Ready, and the `rollout status` below hangs with no other symptom.
CI never sees this: `helm-install-test` and the kind quickstart both build `wardynd` from source, so their image always has `/readyz`.

- The chart **refuses to render** without an admin token or an OIDC issuer: an install with neither brings up a pod that passes its `/healthz` probe and 401s every API route.
- Verify the pod is actually running (not `ImagePullBackOff` — the failure mode when the image is wrong or absent):

```bash
kubectl -n wardyn rollout status deploy/wardyn --timeout=120s
```

## Database (DSN) — two modes

- The two snippets below isolate the DSN wiring; both still need the `--set image.repository=... --set image.tag=...` and `--set auth.adminToken.*` flags from [Installation](#installation) — without the first the pod cannot pull, without the second the chart will not render.
- **1. External Secret (recommended).** Create the Secret out-of-band, then point the chart at it (the default `postgres.dsn.secretRef.name` is `wardyn-postgres-dsn`):

```bash
kubectl create secret generic wardyn-pg \
  --from-literal=dsn="postgres://user:pass@postgres-host:5432/wardyn?sslmode=require" \
  --from-literal=age-key="$(docker run --rm "$REGISTRY/wardynd:$TAG" -gen-age-key)" \
  -n wardyn
helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version "$WARDYN_VERSION" -n wardyn \
  --set postgres.dsn.secretRef.name=wardyn-pg \
  --set secrets.ageKeyFromSecret=true \
  --set auth.adminToken.secretRef.name=wardyn-auth
```

- The DSN never appears in the rendered manifests or Helm release history.
- The `age-key` entry is the secret-store identity, and `secrets.ageKeyFromSecret=true` is what points wardynd at it.
- **The chart fails the render if you skip it** ([`templates/secret.yaml`](templates/secret.yaml)): without it the install succeeds, the first boot works, and the pod crash-loops on its second restart:
  - the default identity is ephemeral, so it cannot decrypt what the previous boot wrote to a real Postgres, and setting the key afterwards does not recover those rows.
- Wiring the identity yourself through `env.WARDYN_AGE_KEY`/`extraEnv` satisfies the check too, and `secrets.allowEphemeralAgeKey=true` is the deliberate opt-out for a throwaway install where losing every stored secret on restart is genuinely fine.
- **2. Inline (demo only).** Clear `secretRef.name` and pass the DSN; the chart creates `<release>-secrets`. The DSN lands base64'd in the release — laptop demos only:

```bash
helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version "$WARDYN_VERSION" -n wardyn \
  --set postgres.dsn.secretRef.name="" \
  --set postgres.dsn.value="postgres://wardyn:wardyn-dev@db:5432/wardyn?sslmode=disable" \
  --set auth.adminToken.secretRef.name=wardyn-auth
```

## Boot secrets as files (Vault Agent / CSI)

- By default the chart hands wardynd its DSN, admin token and age key as `env.valueFrom.secretKeyRef`.
- Two things a security review often asks for rule that out: secrets delivered dynamically at runtime, and no pod with a secret in an env var (cloud posture scanners flag it).
- Every secret-carrying wardynd setting therefore has a `<VAR>_FILE` twin holding a **path**; wardynd reads the file once at boot.
- Setting a variable both ways refuses boot (and the render), and so does an empty, unreadable, group- or world-writable file, or one wardynd's own non-root uid owns that others can read.
- **Same Secrets, as files.**
  - `secretFiles.enabled=true` projects the Secrets the chart already wires (either DSN mode above, `auth.adminToken`, the age key) into one read-only volume at `secretFiles.mountPath` (default `/etc/wardyn/secrets`, mode `0440`, readable through `podSecurityContext.fsGroup`) and sets `WARDYN_PG_DSN_FILE`, `WARDYN_ADMIN_TOKEN_FILE` and `WARDYN_AGE_KEY_FILE` instead.
  - No secretKeyRef env is rendered.
  - It is **off by default** because it needs a wardynd image that reads `*_FILE` (0.7.12 or later): an older pinned `image.tag`/`image.digest` would boot with no DSN.
  - Turning it on for an existing install changes only the delivery.

```bash
helm upgrade wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version "$WARDYN_VERSION" -n wardyn \
  --reuse-values --set secretFiles.enabled=true
```

- **Vault Agent injector or Secrets Store CSI.**
  - Point `env.WARDYN_<NAME>_FILE` at the path the agent or CSI volume writes, and leave the matching chart source empty.
  - For the DSN that means `postgres.dsn.secretRef.name=""`, since it has a non-empty default.
  - A CSI volume goes in through `extraVolumes` / `extraVolumeMounts`.
  - The chart counts a `_FILE` entry in `env`/`extraEnv` as that secret being wired: it satisfies the auth and age-key render checks, and naming it beside the chart's own source is refused.
  - The non-chart secrets (`WARDYN_OIDC_CLIENT_SECRET`, `WARDYN_DIRECTORY_CLIENT_SECRET`, `WARDYN_AUDIT_SINKS`, `WARDYN_PG_MIGRATE_DSN`) take the same route.
  - Full Vault Agent and CSI examples: [docs/operations/secrets-and-keys.md](../../../docs/operations/secrets-and-keys.md).

## Multi-user (admin/member RBAC)

> This is the multi-user path. Admins read on; a member joining this deployment wants [docs/USERS.md](../../../docs/USERS.md).

- Wardyn has a real two-role model — every OIDC session carries an **admin** or **member** role, derived at login (`internal/auth/oidc`'s `deriveRole`).
- `env.WARDYN_OIDC_ISSUER` alone would only enable SSO (everyone signs in as admin, the pre-0.5 behaviour) — which is why the chart **refuses to render** it alone; `env.WARDYN_OIDC_ROLE_MAP` (or, at minimum, `env.WARDYN_OIDC_OPERATOR_EMAILS`) is what turns SSO into RBAC.
- Full semantics (ownership scoping, the approval kind-restriction, the policy clamp, the admin-token ceiling): [docs/OPERATIONS.md's "Multi-user: who can change what"](../../../docs/OPERATIONS.md#multi-user-who-can-change-what).
- A worked, end-to-end setup for Entra ID App Roles specifically (the manifest, "assignment required", and the `email_verified` trap) lives in the `wardyn-k8s-setup` Claude Code skill ([`.claude/skills/wardyn-k8s-setup/SKILL.md`](../../../.claude/skills/wardyn-k8s-setup/SKILL.md)).
- A minimal end-to-end values snippet — an existing OIDC app registration, two Entra App Roles already created (`Wardyn.Admin`, `Wardyn.Member`), the legacy allowlist kept as a safety net:

```yaml
env:
  WARDYN_OIDC_ISSUER: "https://login.microsoftonline.com/<tenant-id>/v2.0"
  WARDYN_OIDC_ROLE_MAP: "Wardyn.Admin=admin,Wardyn.Member=user"
  WARDYN_OIDC_DEFAULT_ROLE: "user"          # unmatched users land here instead of being denied
  WARDYN_OIDC_OPERATOR_EMAILS: "platform@corp.example"  # legacy admin safety net, still honored
  WARDYN_GOVERN_ADMIN_RUNS: "true"          # recommended with SSO; see docs/operations/member-mode.md

extraEnv:
  - name: WARDYN_OIDC_CLIENT_SECRET       # 🔒 secret-bearing var — extraEnv, never a literal `env` value
    valueFrom:
      secretKeyRef: {name: wardyn-oidc, key: client-secret}
```

```bash
helm upgrade --install wardyn ./deploy/helm/wardyn -n wardyn \
  --set postgres.dsn.secretRef.name=wardyn-pg \
  --set secrets.ageKeyFromSecret=true \
  --set auth.adminToken.secretRef.name=wardyn-auth \
  -f rbac-values.yaml   # the snippet above
```

- Where admins sign in with SSO, set `env.WARDYN_GOVERN_ADMIN_RUNS` so their runs are governed like a member's. It refuses Record Mode unless `WARDYN_GOVERN_ADMIN_RUNS_EXEMPT=recording`, and it governs admin-role personal tokens, so check CI first ([Constrained-admin mode](../../../docs/operations/member-mode.md#constrained-admin-mode)).
- Keep `auth.adminToken` configured even with OIDC set up:
  - the admin token always authenticates as admin (one shared credential, no per-human identity to demote), which is the recovery path if a role-map typo ever locks every human out.
- Set `env.WARDYN_OIDC_ROLE_MAP` on its own (no `extraEnv`/Entra changes) against an EXISTING OIDC-only install to turn on RBAC for the first time;
  - it takes effect on each user's next login (a session signed before the role map existed carries no role and is never treated as authenticated).
- By default a console session ends at the identity provider's ID token expiry, about an hour on Entra ID.
- To make it last longer (or shorter), set `env.WARDYN_OIDC_SESSION_TTL` (a duration, at most `24h`; boot refuses more).
- For a session that lasts while it is used, set `env.WARDYN_OIDC_SESSION_RENEW_CAP` and `env.WARDYN_OIDC_SESSION_IDLE_TIMEOUT` instead ([who-gets-in.md](../../../docs/operations/who-gets-in.md#how-long-a-console-session-lasts)).
- Pair a longer session with `env.WARDYN_ROLE_STAMP_TTL`: nothing else re-checks the identity provider during a session, so a person disabled only there keeps the console until the session TTL runs out.
- See [docs/ENV.md](../../../docs/ENV.md).
- **`env.WARDYN_OIDC_ROLE_MAP` is the bootstrap layer, not the only editor.**
  - Once the install is live, an admin adds, edits and removes further mappings without a redeploy from the console's Getting Started → People step (`GET`/ `POST /access/mappings`, `DELETE /access/mappings/{id}`);
    - a console row can never override a chart key (the chart always wins a collision; a colliding console write is refused at write time, 400)
    - and takes effect at the mapped person's next sign-in, never retroactively.
  - An email-shaped console mapping is refused by default, the same posture an Entra deployment should already want; set `env.WARDYN_OIDC_ALLOW_EMAIL_MAPPINGS=true` only when this deployment genuinely has no usable App Role or `groups` claim to key on instead.
  - A full walkthrough of that surface — the merged table, the posture-flip and lockout guards, the preview panel — is [docs/OPERATIONS.md's "Who decides who gets in"](../../../docs/OPERATIONS.md#who-decides-who-gets-in-chart-vs-console-vs-idp).
- [`deploy/azure-entra-sso/`](../../azure-entra-sso/) is a scripted, worked validation of this entire path against a real (free-tier, throwaway) Entra tenant;
  - tenant prep, app registration, three users exercising both the App Role and `groups`-claim mappings, and the two independent denial gates ("assignment required" on the Enterprise Application vs. Wardyn's own `no_role`).
- Run it end to end before trusting any of this against a tenant that matters.

- **Flipping `auth.adminToken.secretRef.name` on an install that started inline can delete your own recovery token.**
  - [`templates/secret.yaml`](templates/secret.yaml) only renders the inline admin-token Secret while `secretRef.name` is empty and `auth.adminToken.value` is set;
    - the moment an upgrade sets `secretRef.name` (e.g. `--set auth.adminToken.secretRef.name=wardyn-auth`), that condition goes false, the template stops rendering,
    - and Helm deletes the Secret the Deployment's `secretKeyRef` still points at — `CreateContainerConfigError`, with no admin token left to sign in with.
  - Create and populate the target Secret yourself (as in [Installation](#installation) above) **before** the upgrade that sets `secretRef.name`, never after.

## Leaver deprovisioning (SCIM)

- `scim.enabled=true` lets an identity provider suspend and purge a person over SCIM 2.0 (`<base path>/scim/v2/Users`).
- SCIM only removes access: it never grants a role or rebinds an identity.
- The leaver runbook, the purge steps and the residual risks are in [docs/OPERATIONS.md "Leavers and SCIM"](../../../docs/OPERATIONS.md#leavers-and-scim).

1. Create a Secret you own, with a bearer of at least 32 bytes under `scim-token` (and, only while rotating, the next one under `scim-token-next`):

   ```sh
   kubectl -n wardyn create secret generic wardyn-scim --from-literal=scim-token="$(openssl rand -hex 32)"
   ```

2. Install with `--set scim.enabled=true --set scim.tokenSecretRef=wardyn-scim`.
   - The chart renders `WARDYN_SCIM_TOKEN` and `WARDYN_SCIM_TOKEN_NEXT` from that Secret (the second is optional), plus `WARDYN_SCIM_PURGE_AFTER` from `scim.purgeAfter` and `WARDYN_SCIM_LEAVER_WORKSPACES` from `scim.leaverWorkspaces`.

| Value | Default | Meaning |
|---|---|---|
| `scim.enabled` | `false` | Mount the SCIM routes. Off renders no `WARDYN_SCIM_*` variable |
| `scim.tokenSecretRef` | `""` | Name of your Secret holding `scim-token` and, optionally, `scim-token-next`. Required when enabled |
| `scim.purgeAfter` | `720h` | Delay from suspension to the automatic purge. `0` disables it; a SCIM `DELETE` still purges |
| `scim.leaverWorkspaces` | `reassign` | `reassign` hands a purged person's workspaces to the operator; `keep` leaves them |

- The render refuses `scim.enabled` without `scim.tokenSecretRef`, and refuses a `WARDYN_SCIM_*` variable (or a `_FILE` twin) in `env` or `extraEnv` beside it, because wardynd refuses to boot with a secret set both ways.
- To deliver the bearer as a file instead, leave `scim.enabled` false and set `WARDYN_SCIM_TOKEN_FILE` in `extraEnv`.
- Wardynd also refuses to boot, whatever delivers the token, without OIDC on a single-tenant Entra issuer and without TLS (set `env.WARDYN_TLS_TERMINATED=true` when the ingress terminates it).

## Kubernetes runner substrate (`k8s.enabled`)

- Off by default.
- Turning it on makes wardynd itself create/manage sandboxes as pods in this cluster (`internal/runner/k8s`) instead of the Docker Compose path —
  - a completely separate confinement substrate (L1, NetworkPolicy-backed, proven live by a boot-time egress canary) from the Compose stack's L0 (structural, no-default-route) one.

> [!WARNING]
> **Boot-time canary trap: a pre-existing default-deny NetworkPolicy in `k8s.runsNamespace`.**
> The canary's phase A applies no NetworkPolicy of its own — it exists only to prove the cluster is reachable at all before phase B proves Wardyn's own deny-all rule takes effect.

- If the namespace already carries a default-deny NetworkPolicy from something else (a cluster-wide baseline, another operator's policy), phase A is blocked too,
  - and wardynd refuses to boot with an INDETERMINATE verdict — indistinguishable from a genuinely broken cluster, even though per-run confinement would work fine once Wardyn's own allow-rules are in place.
- Use a namespace with no ambient default-deny for `k8s.runsNamespace`, or **exempt Wardyn's pods from the existing policy's own `podSelector`**
  - e.g. a `matchExpressions` entry with `key: wardyn.managed`, `operator: NotIn`, `values: ["true"]`, so the ambient policy simply stops selecting them and Wardyn's per-run policies are the only ones that apply.

- Can't get an exemption in place right away?
- `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1` boots anyway — but ONLY for the case phase A's pod actually ran and could not connect (exit 1).
- It is not a general override: a canary that never ran at all (an image pull failure, no scheduler capacity) still blocks boot with no acknowledgment path,
  - and it is a different variable from the CNI-enforcement `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` above — acknowledging an ambient deny is not the same claim as downgrading an enforcement refusal.

> [!WARNING]
> **Do NOT instead add a separate allow policy for `wardyn.managed=true`.**

- NetworkPolicy allows are purely additive and every sandbox pod (agent *and* proxy) carries that label,
  - so such a policy would widen every run's egress past Wardyn's per-run deny+proxy-only rule — and it would flip the canary's phase B to "CNI does not enforce", inviting `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` and fully unconfined runs.

- The ack above only lets wardynd boot past phase A — it says nothing about the proxy pod's OWN egress to `WARDYN_CONTROL_PLANE_URL` (where every run's session recording uploads to).
  - A cluster-wide baseline deny or a mesh authorization policy can still drop that hop even with the ack in place, and Wardyn's own per-run NetworkPolicy allows cannot override a platform-applied deny elsewhere (allows are additive-only).
  - The site-config connectivity probe's `warning` field and `timed_out` state ([`docs/OPERATIONS.md`](../../../docs/OPERATIONS.md#testing-it-two-probes-not-a-courtesy-button), "Testing it: two probes, not a courtesy button") are how you find out — check them after install.

```bash
kubectl create namespace wardyn-runs

helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version "$WARDYN_VERSION" -n wardyn \
  --set auth.adminToken.secretRef.name=wardyn-auth \
  --set postgres.dsn.secretRef.name=wardyn-pg \
  --set secrets.ageKeyFromSecret=true \
  --set serviceAccount.automount=true \
  --set k8s.enabled=true \
  --set k8s.runsNamespace=wardyn-runs \
  --set k8s.proxyImage="$REGISTRY/wardyn-proxy:$TAG" \
  --set-file defaultPolicy=examples/policies/demo.json
```

- `k8s.enabled`: turns on the wiring below.
  - Renders two `ValidatingAdmissionPolicy` objects with bindings, `<namespace>-<fullname>-<hash>-keep-service` and `-keep-endpoints`, for the runs namespace. They hold wardynd's creates, updates and deletes to a run's own ClusterIP Service, named for the run, with no selector and no external IPs, and to EndpointSlices labelled for such a Service.
    - They need Kubernetes 1.30+ serving `admissionregistration.k8s.io/v1` and fail closed; the chart refuses to render otherwise. They select wardynd's ServiceAccount only.
    - They render only with `k8s.admissionPolicies.create` and either `k8s.runService.enabled` or MCP own-sandbox on: `k8s.mcpOwnSandbox.enabled`, or a `WARDYN_MCP_OWN_SANDBOX` env or extraEnv entry. See below.
  - **Requires `serviceAccount.automount=true`** — the chart refuses to render otherwise (the substrate drives the API server directly via client-go, which needs the pod's own projected ServiceAccount token;
    - `automount=false` is the chart's own default, since a non-k8s wardynd calls no API server at all).
  - The substrate advertises only `[CC1]` until a RuntimeClass is pinned,
    - and since 0.7.8 the image's baked-in default policy floors at **CC1**, so a stock install renders and runs with no override at all — it simply runs at Fence.
  - Pin `k8s.runtimeClasses.CC2` (or `.CC3`) to make a stronger class available; runs then take the strongest one installed by default.
  - (Before 0.7.8 the baked floor was CC2 and the chart refused to render this shape rather than let every run be refused at launch; both the floor and that refusal are gone.)
- `k8s.rbac.create`: render the RBAC objects below.
  - Default `true`.
  - Set `false` when a platform team provisions equivalent RBAC out-of-band (e.g. GitOps-managed roles on a managed cluster) and would rather this chart not manage its own copy;
    - you are then responsible for granting `serviceAccount.name` the exact verbs documented below.
- `k8s.kernelEnforce.enabled`: Tetragon enforcement for `kernel.enforce: on` runs; default `false`. Tested on Kubernetes 1.37.0 with Tetragon v1.8.0, amd64 nodes only. Its loss guarantee assumes nodes keep ptrace from the agent; leave it off where that cannot be verified. See [kernel enforcement](../../../docs/operations/kubernetes-kernel-enforce.md).
- `k8s.runService.enabled`: give each run its own Service and EndpointSlice (`WARDYN_K8S_RUN_SERVICE`).
  - Default `true`: the agent pod starts beside its proxy and reaches it at the Service's address.
  - Set `false` to start the agent pod once its proxy pod is Ready, reaching that pod's IP, as in 0.11.0-rc.3. With `k8s.mcpOwnSandbox.enabled` off too, the Role has no `services` or `endpointslices` rule and the chart renders no run Service admission policy. An install with `k8s.rbac.create=false` that may not create cluster-scoped objects then needs neither. `watch` on `pods` stays optional.
    - With `k8s.agentSandbox.enabled` off too, the chart renders no admission policy of either kind.
    - `k8s.agentSandbox.keep.enabled` needs it on; wardynd refuses to boot otherwise.
    - On an install whose runs already have a Service, end those runs and let their cleanup finish before you turn it off and remove the verbs (CHANGELOG, Before you upgrade).
- `k8s.mcpOwnSandbox.enabled`: run MCP servers that start from a command, each in a sandbox of its own (`WARDYN_MCP_OWN_SANDBOX`).
  - Default `false`, as in wardynd. The organisation's Local MCP servers setting must be on too.
  - Each such server and its proxy get a Service and an EndpointSlice, whatever `k8s.runService.enabled` says. While this is on, the Role keeps its `services` and `endpointslices` rules and the chart renders both run Service policies.
  - Off, the chart writes no `WARDYN_MCP_OWN_SANDBOX`. An env or extraEnv entry of that name that is on, uses `valueFrom`, or holds a `$(VAR)` reference counts as on.
- `k8s.admissionPolicies.create`: render the two run Service admission policies and their bindings.
  - Unset (the default), it follows `k8s.rbac.create`. Set `false` when a platform team applies equivalent policies itself. Set `true` to render them with `k8s.rbac.create=false`; a 0.11.0-rc.4 install with `k8s.rbac.create=false` sets it before upgrading, or it loses the policies it has.
  - On an existing release, the platform team's policies and bindings take names other than the chart's: the upgrade to `false` deletes the chart's four objects, and an object of the same name with them. The chart's own names suit only a fresh install.
    - Each binding's `policyName` names its own policy, with the chart's namespace selector and wardynd ServiceAccount match. Confirm both bindings enforce `Deny` before that upgrade.
  - With the run Service or MCP servers in their own sandbox on and no policies rendered, the install notes name the policies the platform team must apply.
- `k8s.runsNamespace`: namespace every sandbox (Secret/NetworkPolicies/pods) is created in.
  - **Required with `k8s.enabled=true`** — the chart refuses to render an empty value or the release namespace's own name (the Role and every run would land in the CONTROL-PLANE namespace);
    - `k8s.allowRunsInReleaseNamespace=true` is the explicit opt-out for a laptop demo.
  - The namespace must **already exist** — the chart never creates or labels it — and gets its own Role/RoleBinding plus an extra NetworkPolicy ingress peer
    - (matched on the namespace's built-in `kubernetes.io/metadata.name` label, since an operator-created namespace carries no chart labels)
    - so its proxy sidecars can still reach wardynd's `internal` TLS port for credential resolves and mints, approval checks, and recording uploads.
  - That port has its own NetworkPolicy rule (this namespace plus the runs namespace) and never inherits `networkPolicy.ingress.from`.
  - The runs namespace is granted that port only, never `http`.
- `k8s.proxyImage`: the wardyn-proxy sidecar image (`WARDYN_PROXY_IMAGE`) — also what the boot-time egress canary launches.
  - **Required — the chart refuses to render without it** (like `serviceAccount.automount` above): the k8s runner substrate refuses to construct on an empty value (`errProxyImageUnset`), which is a boot-time failure, not a per-run one —
    - wardynd itself never comes up, it does not boot fine with runs merely failing closed.
  - **Bump it in lockstep with `image.tag`**: the sidecar's config is written by whatever wardynd is running, so an older sidecar meets config keys its binary does not know.
  - Since 0.7 the sidecar decodes that config strictly and refuses to start on a key it cannot honour (naming the key),
    - so a skew shows up as a failed proxy sidecar rather than as a policy silently half in force.
  - See "Build and push wardynd" above for how to build and push it ([`deploy/compose/Dockerfile.proxy`](../../compose/Dockerfile.proxy)).
- `k8s.imagePullSecret`: optional pre-existing Secret name (`WARDYN_K8S_IMAGE_PULL_SECRET`) threaded onto every pod the substrate creates (agent, proxy, canary) — separate from `image.pullSecrets`, which is only for wardynd's own image.
- `k8s.sandbox.{nodeSelector,tolerations,affinity,priorityClassName,podAnnotations,podLabels}`: where every sandbox pod goes (`WARDYN_K8S_SANDBOX_PLACEMENT`).
  - The agent pod, the proxy pod and the boot-time canary all take it; the top-level `nodeSelector`, `affinity` and `tolerations` place wardynd only.
  - wardynd refuses to boot, naming the key, on a reserved label (`wardyn.managed`, `wardyn.run-id`, `wardyn.component`) or on any `kubernetes.io/` or `k8s.io/` annotation or label except `cluster-autoscaler.kubernetes.io/safe-to-evict`, which is never set by default.
- `k8s.userNamespaces.enabled` (`WARDYN_K8S_USER_NAMESPACES`, default `false`): CC1 agent and proxy pods use `hostUsers: false` after a boot probe, and each such pod is pinned to its own qualified node. See [Pod hardening](../../../docs/operations/k8s-pod-hardening.md).
- `k8s.readOnlyRoot.enabled` (`WARDYN_K8S_READONLY_ROOT`, default `false`): a read-only root on the release's agent images, matched by digest in any registry. `k8s.readOnlyRoot.images` (`WARDYN_K8S_READONLY_ROOT_IMAGES`, a list, default empty) adds the digests of agent-claude-code or agent-full images you build from this release's recipe, each `<name>@sha256:<64 hex>`.
- `k8s.readNamespaceLabels` (`WARDYN_K8S_READ_NAMESPACE_LABELS`, default `false`): adds `get` on the runs namespace, by name, for the setup status's Pod Security row.
- `k8s.readNodes` (`WARDYN_K8S_READ_NODES`, default `false`): adds `list` on `nodes` to the ClusterRole so preflight and create can warn that no node a run may be placed on is large enough.
  - It compares a run's requests to node size, honouring `k8s.sandbox.*`, never to free capacity: pods of other namespaces are invisible to wardynd, and the scheduler stays the authority.
  - It also shortens a start wait.
    - A pod the scheduler reports `Unschedulable` fails at the start timeout, not the capacity wait, when a Ready node exists and none passes the `k8s.sandbox.*` selector, affinity and taints.
    - Cordon, not-ready and autoscaler deletion taints are not counted, and zero nodes keeps the wait.
    - A pool the autoscaler scales from zero reads as no match while other nodes are healthy, so leave the flag off for it.
  - Without it the warning is absent.
  - With no ResourceQuota in the runs namespace, it is also how wardynd measures the cluster at boot to propose the cluster runner's limits. With neither, the runner gets none and takes no run until an admin sets them. The kind quickstart turns it on for that.
  - Separately and always on, the runner Role has `list` on `resourcequotas`: a run that cannot fit the runs namespace's quota is refused before it is created (`namespace_quota_exceeded`),
    - and one that would fill a quota to 90% or more is warned; a quota wardynd may not read is reported as unreadable, never as empty.
- `k8s.agentSandbox.enabled` (`WARDYN_K8S_AGENT_SANDBOX`, default `false`): creates each run's agent pod through a [kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) `Sandbox` instead of directly.
  - Off adds no RBAC, policy, CRD or env of its own.
  - Supported with agent-sandbox v1.0.9 only (beta `agents.x-k8s.io/v1beta1`). Install its controller and CRD first: this chart installs neither.
  - Needs `k8s.enabled=true` and an enforced NetworkPolicy; the chart refuses `k8s.allowUnenforcedNetPol` and `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL`, including one set through `extraEnv` `valueFrom`, which it cannot read.
  - Adds `patch` on `pods` and `create`, `get`, `list`, `delete` on `sandboxes.agents.x-k8s.io` to the runner Role, nothing to the ClusterRole.
  - Also renders two `ValidatingAdmissionPolicy` objects with bindings (`<namespace>-<fullname>-<hash>-sandbox-pod-gate` and `-ungate`) for the runs namespace.
    - The first selects pod creates by the controller's identity (`k8s.agentSandbox.controller`, default the upstream ServiceAccount). It refuses one without the `wardyn.dev/verify` scheduling gate or a `Sandbox` owner, or one that names a node.
    - The second selects an update of a pod that held the gate. Only wardynd's own ServiceAccount may remove the gate, and the same write may not change labels, annotations, owners, images, tolerations, node selector, affinity, the deadline or the node, or add an ephemeral container.
    - They need Kubernetes 1.30+ and fail closed. Other identities, Wardyn's own pods included, are not selected.
    - The guarantee covers create and gate-removal hooks, and only while those two identities are configured right. A kind run has not yet proven it.
    - A refused create is retried by the controller and shows as `SandboxPodCreateFailed` events on the `Sandbox`.
  - Refused with `k8s.ackAmbientDefaultDeny` or `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY` too, as a literal or a `valueFrom`.
  - `k8s.agentSandbox.keep.enabled` (`WARDYN_K8S_AGENT_SANDBOX_KEEP`, default `false`, **experimental**): keeps an ended interactive `claude-code` or `codex-cli` run whose work folder is a kept drive, and revives it. Needs `k8s.agentSandbox.enabled=true`.
    - Needs the per-run Service on (`k8s.runService.enabled`) and the Role's per-run Service verbs, which the chart grants with it; a Role you write yourself must grant them. It adds no other verb. See [keep and revive](../../../docs/operations/kubernetes-agent-sandbox.md#keep-and-revive).
- `k8s.adoption.namespaces` (`WARDYN_K8S_ADOPTION_NAMESPACES`, default `[]`): namespaces whose pods Wardyn holds at admission and checks against a run before they start. Each must be dedicated to governed pods. See [kubernetes-adopted-pods.md](../../../docs/operations/kubernetes-adopted-pods.md).
- `k8s.warmPools` (`WARDYN_K8S_WARM_POOLS`, default `[]`, **experimental**): idle placeholder pods per pool that hold room on a node with the pool's image pulled. No new Role verb. See [Kubernetes: warm pools](../../../docs/operations/kubernetes-warm-pools.md).
  - `k8s.warmPoolPriorityClass.create` (default `true`) renders a PriorityClass of value -10 that never preempts. `.name` names it (`WARDYN_K8S_WARM_PRIORITY_CLASS`).
- `runner.sandbox.defaultResources.cpuMillis` / `.memoryMiB`: the size of a run whose policy sets no resources (`WARDYN_SANDBOX_DEFAULT_CPU_MILLIS` / `WARDYN_SANDBOX_DEFAULT_MEMORY_MIB`).
  - Ships at 1000m/2048Mi so a run fits a shared node; set 2000/4096 to keep the pre-0.8.6 size.
  - `runner.sandbox.proxyResources` sizes each run's `wardyn-proxy` sidecar (500m/256Mi).
- `runner.ignoreVMBoundary` (`WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY`): `true` stops a virtual machine run's own boundary meeting a confinement class, for every run; a VM run is then held to its runner's container classes. `false` (default) lets it count.
- `runner.sandbox.requestRatio` (`WARDYN_SANDBOX_REQUEST_RATIO`): agent pod requests as a fraction of limits, in (0, 1]; empty (default) keeps requests equal to limits.
  - Below 1 the pod is Burstable and a pod over its memory request is an eviction and OOM-kill candidate under node pressure.
  - The proxy pod stays Guaranteed.
  - Sizing a node: with no ratio, a run whose policy sets no resources requests its limits. With the chart's defaults that is 1000m CPU and 2048 MiB for the agent pod, plus 500m and 256 MiB for the proxy pod.
  - `requestRatio: "0.5"` makes that agent pod request 500m and 1024 MiB; its limits and the proxy pod's requests do not change. A run with an Azure route gate gives its proxy pod 400 MiB.
  - Placement is not under `runner.sandbox.*`: where a sandbox pod goes (`nodeSelector`, `tolerations`, `affinity`, `priorityClassName`, `podAnnotations`, `podLabels`) is `k8s.sandbox.*`, listed above.
- `k8s.runtimeClasses.CC2` / `.CC3`: pins a Confinement Class to a RuntimeClass NAME already registered in the cluster (`WARDYN_CONFINEMENT_MAP`), e.g. `--set k8s.runtimeClasses.CC2=gvisor`.
  - Unlike Docker's well-known runtime family names, a RuntimeClass object name is operator-chosen and carries no platform convention Wardyn can guess;
    - CC2/CC3 stay unadvertised (CC1-only) until pinned here to a RuntimeClass whose `.Handler` actually delivers that class's isolation.
  - Running CC3 on a managed cluster with Kata, for a pool whose RuntimeClass is named `kata-vm-isolation` with handler `kata`:
    ```
    helm upgrade --install wardyn ... --set k8s.runtimeClasses.CC3=kata-vm-isolation
    ```
    - The value is the RuntimeClass NAME, which may be anything. CC3 is advertised only when that class exists in the cluster and its HANDLER is non-empty and does not start with `runc`, `crun`, `sysbox` or `runsc` (the list is in [`internal/runner/sandbox.go`](../../../internal/runner/sandbox.go); `kata`, `kata-qemu` and `krun` pass).
    - A missing class, an empty pin or a refused handler makes a CC3 run fail to start; it never falls back to the node's default runtime.
    - The RuntimeClass is set on the agent pod only. The `wardyn-proxy` pod runs on the node's default runtime, outside the guest.
    - On a managed Kata pool, let the RuntimeClass's own `scheduling` pin the CC3 pods onto Kata nodes. RuntimeClass scheduling (a pool's selector and toleration) applies to that class's pods only, and a pinned class that tolerates a pool's taint needs a scheduling.nodeSelector too; see the isolated pool section of [Kubernetes runners](../../../docs/operations/k8s-runners.md).
      - Leave the pool's toleration and selector out of `k8s.sandbox.*`, which reaches every sandbox pod: a runner toleration for the class's taint is refused at boot.
      - This relies on the RuntimeClass carrying `scheduling`; check that yours does, because a self-installed class may not.
    - Offering CC3 changes runs that exist today. A run that holds a write-capable grant, or an `api_key` for a host outside the baseline, is raised to CC3. Before CC3 is offered such a run is refused; once it is offered, each one needs a Kata slot, so size the pool for them.
    - Set an organisation default barrier before you offer CC3. A launch that names no barrier gets the organisation's default; with none set it gets the strongest class offered, so every such run moves to the Kata pool when CC3 appears.
    - Agent limits (`runner.sandbox.defaultResources`, or the policy's resources) become the pod's CPU and memory limits, and its requests equal them unless `runner.sandbox.requestRatio` is set.
    - A Kata guest is sized from those limits (CPU and memory), not from the node. Size JVM heaps under `memory_mib`.
    - CC2 stays unadvertised on a cluster with no gVisor (`runsc*`) handler: leave `k8s.runtimeClasses.CC2` empty.
    - A Linux VM sandbox (`k8s.linuxVM=true` in the `wardyn-runnerd` chart, not this one) refuses drives and recording; see [Linux VM sandboxes](../../../docs/operations/linux-vm-sandboxes.md#on-a-kubernetes-runner).
    - Not proven: CI does not run Kata, because the conformance test skips where none is installed.
    - A field report shows CC3 runs and `k8s_pvc` drives (a block-storage CSI disk, ReadWriteOnce) working on a managed Kata pool at 0.10.3.
    - The unit tests use a fake clientset with class `kata` and handler `kata-qemu`, plus a `kata-vm-isolation` / `kata` row, so this pairing has never run on a real cluster.
    - Unknown: shared (ReadWriteMany) drives under Kata, and how a `requestRatio` below 1 interacts with a VM sized from limits.
    - The canary runs on the CC3 pool and withdraws CC3 unless it proves NetworkPolicy there.
    - Nothing here states what your cloud's node pools support (sizes, hardening modes, scanners); check your provider's documentation.
- `k8s.apiServer.ports`: port(s) the control-plane NetworkPolicy opens so wardynd can reach the API server.
  - Defaults to `[443, 6443]` — `kubernetes.default.svc`'s Service port (443, what client-go's in-cluster config always targets) PLUS the typical kubeadm/kind apiserver backend port (6443):
    - on iptables-mode kube-proxy + Calico, the DNAT to that backend port happens BEFORE Calico evaluates egress, so `[443]` alone fails this rule closed on that (common) combination.
  - Override/extend for a different apiserver port or a CNI/dataplane that evaluates pre-DNAT.
- **`k8s.apiServer.to`: empty (any destination) by default — this is a REAL WIDENING, not a narrow rule.**
  - Like the Postgres egress rule right above it in the rendered NetworkPolicy, an empty `to` allows the ports above to ANY destination,
    - because the apiserver is frequently not a selectable pod (a managed control plane, or static pods no podSelector/namespaceSelector can match)
    - there is no generically-correct default peer.
  - **Scope this in any cluster where "wardynd can reach 443/6443 anywhere" is not an acceptable posture** — set it to a raw `NetworkPolicyPeer` list (same shape as `networkPolicy.egress.extra`), e.g. an `ipBlock` naming your cluster's actual apiserver/load-balancer CIDR.

- RBAC ships least-privilege: the namespaced Role covers exactly the verbs the substrate issues (pods create/get/list/watch/delete/deletecollection; `pods/ephemeralcontainers` update;
- `pods/exec` get+create — the exec subresource's websocket transport issues GET, SPDY issues POST, and the driver tries websocket first; `pods/log` get, which streams an exec run's output into its tail for `GET /runs/{id}/output`;
- secrets create/delete/deletecollection and networkpolicies create/list/delete/deletecollection — deliberately **no** `get`, `list` or `watch` on `secrets`:
- every one of those returns the object's body, RBAC cannot scope a list by label, and wardynd never reads a Secret back.
- `services` create/get/delete and `endpointslices` create/get/update/deletecollection: each run's own Service and each MCP server's own Services, no list or watch, and only with `k8s.runService.enabled` or `k8s.mcpOwnSandbox.enabled`;
- `list` on `networkpolicies` alone is what the orphan sweep needs to reach a run whose pods are both gone, and it is asked for best-effort — a Role without it degrades the sweep rather than killing it;
- `events` list only, so an image pull reads as "Downloading the image" rather than ContainerCreating — a Role without it keeps the old wording and nothing else changes;
- `pods` list in the `metrics.k8s.io` group, one namespaced PodMetrics read per sweep tick, so idle auto-stop counts CPU work inside a sandbox —
- a Role without it, or a cluster without metrics-server, keeps idleness on attaches and egress and the setup checklist's Idle detection row says so);
- the cluster-scoped ClusterRole covers `runtimeclasses` get only (RuntimeClass is never namespaced, and the driver only ever resolves one by name).
- One rule is conditional, and it is the only one switched twice: `persistentvolumeclaims` get+create, rendered only with `drives.enabled`, plus `delete` only with `drives.reclaim.enabled` — see [User drives](#user-drives-drivesenabled) below.
- A run's `disk_mib` cap needs **no new verb**: `ephemeral-storage` is a field on the pod spec the runner already creates, and eviction is read back through the `pods: get` the Role already has.
- `watch` on `pods` only wakes the pod waits (a start, a stop, a task's exit, the canary); each wait still decides on a `get` or `list`. A Role you write yourself under `k8s.rbac.create=false` may leave it out: the waits then poll as before and wardynd logs one warning per runs namespace.
- With `WARDYN_START_AFTER_READBACK=on`, a run with extra containers needs `pods: patch` for wardynd in the runs namespace and Kubernetes 1.30 or later; without either, such runs are refused at create. The chart adds the verb when the setting is `on`, or unreadable (a `valueFrom` or `$(VAR)`). With `k8s.rbac.create=false`, add it yourself.

- **Two releases on one cluster is supported.**
  - The namespaced objects are named from the release, and the cluster-scoped ones additionally carry the release namespace and a hash — `<namespace>-<fullname>-<hash>-k8s-runtimeclasses`, so `helm install wardyn -n team-a` renders `team-a-wardyn-0f08a3b2-k8s-runtimeclasses`.
  - Without that prefix, `helm install wardyn -n team-a` and `helm install wardyn -n team-b` would both want the same global name,
    - and uninstalling either would take the other's RuntimeClass read permission with it (every CC2/CC3 run in the survivor then fails on a 403 nothing explains).
  - Upgrading a release installed before 0.7 renames both objects in place, which Helm handles as an ordinary create-then-prune.
  - The eight admission policies and bindings (`sandbox-pod-gate`, `-ungate`, `keep-service`, `-keep-endpoints`, and the four `adoption-*` ones for `k8s.adoption.namespaces`) and the warm-pool PriorityClass are cluster-scoped too, so they are named `<namespace>-<fullname>-<hash>-<suffix>`, for example `team-a-wardyn-0f08a3b2-sandbox-pod-gate`.
    - `<hash>` is the first 8 characters of the SHA-256 of `<namespace>/<fullname>`. Namespace `a-b` with release `c` and namespace `a` with release `b-c` therefore get different names.
    - The readable `<namespace>-<fullname>` part is cut so the whole name stays within 63 characters, and the suffix is kept whole. The adoption names cut that part to 32 characters.
    - A name you set in `k8s.warmPoolPriorityClass.name` is kept as written.
  - **Upgrade note.** Helm creates the new names and stops rendering the old in one revision, so the old policies can enforce until the new ones exist. A script that selects a policy by its full name needs the new one; the label `app.kubernetes.io/part-of=wardyn` still selects them.
  - The adoption names keep one prefix, `WARDYN_K8S_ADOPTION_POLICY_PREFIX`, which the chart now sets to `<namespace>-<fullname>-<hash>`. Until the Deployment has rolled, the old wardynd reads names Helm has pruned, so a governed namespace reads not ready; the new policies still hold its pods.
  - **Upgrading from 0.12.0-rc.1 through rc.4.** The generated names above, and the RuntimeClass ClusterRole and binding, change on upgrade, including names rc.1 to rc.4 already cut with a hash. A name you set, such as `k8s.warmPoolPriorityClass.name`, keeps its name. Nothing in the chart's values changes.
    - Run these steps as one Bash script under `set -euo pipefail`, with `yq` v4 and `kubectl` on the PATH. It saves the release's cluster-scoped objects to `old.txt`, upgrades, saves them again to `new.txt`, and prints only leftovers.
      ```bash
      set -euo pipefail
      rel=wardyn ns=wardyn chart=./deploy/helm/wardyn   # set these three
      kinds='.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding" or .kind == "PriorityClass" or .kind == "ClusterRole" or .kind == "ClusterRoleBinding"'
      inventory() { helm get manifest "$rel" -n "$ns" | yq -N "select($kinds) | .kind + \"/\" + .metadata.name" | sort; }
      inventory > old.txt; [ -s old.txt ]
      helm upgrade "$rel" "$chart" -n "$ns" >&2   # add your usual flags
      inventory > new.txt; [ -s new.txt ]
      comm -23 old.txt new.txt > gone.txt
      keep=()
      while read -r c; do
        kind=${c%%/*} name=${c#*/} found=
        for s in sandbox-pod-gate sandbox-pod-ungate keep-service keep-endpoints adoption-pod-create adoption-pod-ungate adoption-pod-released adoption-netpol warm-placeholder k8s-runtimeclasses; do
          if [[ $name == *-$s ]] && grep -q "^$kind/.*-$s\$" new.txt; then found=1; fi
        done
        if [ -z "$found" ]; then echo "no replacement in new.txt for $c: stop and investigate" >&2; exit 1; fi
        own=$(kubectl get "$kind" "$name" --ignore-not-found -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}/{.metadata.annotations.meta\.helm\.sh/release-namespace}')
        if [ "$own" = "$rel/$ns" ]; then keep+=("$c"); fi
      done < gone.txt
      if [ "${#keep[@]}" -gt 0 ]; then printf '%s\n' "${keep[@]}"; fi
      ```
    - It stops with a non-zero exit before it prints the leftover list on stdout if any step fails, `helm upgrade` included; Helm's own upgrade report goes to stderr. It also stops if either inventory file is empty, or if a changed name has no replacement of the same kind and suffix in `new.txt`. Stop and investigate.
    - A leftover is printed only if its `meta.helm.sh/release-name` and `meta.helm.sh/release-namespace` annotations name this release and namespace. Helm sets those two annotations when it installs an object, and the chart's templates do not. An object without them is not this release's.
    - Never judge an object by whether its name has a hash, and never pipe the list into `kubectl delete`. Review it, then delete each entry by hand once its replacement is listed.
  - Placeholder pods already running keep the old class name and their priority until wardynd replaces them. Until the Deployment has rolled, the old wardynd's placeholder creates are refused once Helm has pruned the old class.

### SPIRE identity (`spire.enabled`)

- **Experimental, off by default.** `spire.enabled=true` selects the spire identity provider (`WARDYN_IDENTITY=spire`): each run token is a SPIRE JWT-SVID, and each run's proxy pod is attested for its own X.509-SVID. See [SPIRE identity](../../../docs/operations/spire.md).
- The chart installs no SPIRE. Install the server, the agents and the SPIFFE CSI driver from upstream first, with an entry for wardynd that carries `-admin`.
- Values:
  - `spire.csiDriver` (default `csi.spiffe.io`) and `spire.socketPath` (default `/spiffe-workload-api/spire-agent.sock`);
  - `spire.server.address`, `spire.server.port` (default `443`) and `spire.server.namespace`, all required, and `spire.server.targetPort` (default `8081`, a number from 1 to 65535), the server pod's own port for the egress rule. The defaults are upstream's Service and pod ports;
  - `spire.parentId`, required: the node alias that parents run entries, selecting this cluster's agents only;
  - `spire.proxyServiceAccount` (default `wardyn-proxy`).
- On, the chart sets the four `WARDYN_SPIRE_*` variables, `WARDYN_POD_SERVICE_ACCOUNT` from the pod's own spec, and `WARDYN_K8S_SPIFFE_CSI_DRIVER` and `WARDYN_K8S_SPIFFE_PROXY_SERVICE_ACCOUNT`.
- `WARDYN_SPIRE_SELECTORS` is rendered from the same runs namespace as `WARDYN_K8S_NAMESPACE`, plus the proxy account and the proxy's two labels. wardynd refuses to boot if they disagree.
- It mounts the CSI volume read-only into wardynd, creates the proxy account in the runs namespace with no token and no RoleBinding, and adds one egress rule to the server's namespace and port.
- It refuses to render without `k8s.enabled`, with a proxy account that is empty, `default` or wardynd's own, or with wardynd on `default`.
- Set `env.WARDYN_TRUST_DOMAIN` to SPIRE's trust domain. Docker and remote runners keep the bearer token only.

### User drives (`drives.enabled`)

- Renamed from `userDrives.enabled` in 0.8 (issue #658), a clean break with no alias — a `--reuse-values` upgrade from an older release must set `drives` explicitly; see [docs/sdk.md](../../../docs/sdk.md)'s "Renamed in 0.8" table.
- With `k8s.enabled`, the chart refuses to render while the old `userDrives.enabled` is `true`, since nothing reads it any more: set `drives.enabled=true` and `userDrives.enabled=false` (or delete the `userDrives` block from your values file).
- A **user drive** is per-person storage a run mounts at `/home/agent/drive`.
- An admin registers a drive and allocates it in the console; a member ticks a box on a run.
- Two Kubernetes backends, both claim-based — a pod cannot bind a host path, and Pod Security Standards forbids `hostPath` at Baseline and Restricted alike:

| Backend | What wardynd does | Verb it needs |
|---|---|---|
| `k8s_pvc` (managed) | looks the claim up by name, creates it on first use as `wardyn-drive-<drive-slug>-<home>` with `accessModes: [ReadWriteOnce]` and the allocation as `requests.storage` | `get` + `create` |
| `k8s_pvc_static` (share) | looks the claim up by name; a missing one fails the run | `get` |

- `drives.enabled=true` adds exactly `persistentvolumeclaims: ["get","create"]` to the namespaced Role.
- Leave it on for **any** drive at all: a static share needs `get`, and with the rule absent the LOOKUP is what the apiserver refuses first.
- Off, any drive's run fails at dispatch with a hint naming this switch.
- **The `delete` verb is off by default, and it is a second switch.**
  - A drive outlives every run that mounts it, and the claim carries no `wardyn.run-id` label, so no per-run teardown sweep can ever select it — that holds on every setting.
  - What `drives.reclaim.enabled=true` adds is `delete` on the same rule, for exactly one caller:
  - the operator's explicit `POST /api/v1/drives/{id}/reclaim` (`wardyn drive reclaim`), super-admin only, refused while a pod still mounts the claim, and audited as `drive.reclaim` on every attempt that reaches the cluster.
  - **It destroys a member's stored bytes and nothing undoes it**, so it is opt-in:
    - leave the value unset and this Role is byte-for-byte the one it has always been, every reclaim attempt ends in the apiserver's own `403`,
    - and reclaiming a departed person's storage stays an operator command, run once, deliberately:

```sh
kubectl -n <runsNamespace> delete pvc wardyn-drive-<drive-slug>-<home>
```

- Turn it on when your offboarding runbook calls the API instead.
- Both paths stay supported; only one is the default.
- `deletecollection` is still never granted — a label-scoped sweep would reclaim every claim matching a selector in one call, and a reclaim is one person's object at a time, by name, or it is not reviewable.
- The console's drive preview prints the object name for a principal — paste the sign-in subject FIRST:
  - on a `hash`/`sub` drive the name keys on the first claim, and the API's `home_subject` says which claim it used (the console does not yet show it).
- There is no `list` or `watch` either — the name is derived, never searched for.
- **Ownership.** A pod with a drive gets `fsGroup: 1000` (a GROUP id — it happens to equal the uid every agent image runs as, but this field can never make a volume user-owned) with `fsGroupChangePolicy: OnRootMismatch`.
  - The kubelet applies fsGroup to CSI drivers that declare `ReadWriteOnceWithFSType` volume ownership — block storage, i.e. the managed case.
  - It does **not** apply to an NFS-type volume: a static share is owned by whatever its export says, so map it there (`all_squash,anonuid=1000,anongid=1000`, or per-user `0700` subdirectories).
- **On size**, quoted verbatim from the product's own words, because an allocation is routinely mistaken for a limit:

  > *"Wardyn never enforces a drive's size itself. On Kubernetes the size is the volume request and the storage class decides whether it binds — block disks do, network-share provisioners do not. On Docker a managed drive has no byte cap, the same gap disk_mib has. A share is bounded by its own quota. The size you see is the allocation, not a guarantee."*
- Day-2 detail — backup, offboarding, the per-drive storage class — is in [docs/OPERATIONS.md](../../../docs/OPERATIONS.md)'s "User drives on Kubernetes".
- The full recovery set for a chart install (database, keys, recordings, drives, audit spool) is in [Recovery set by deployment](../../../docs/OPERATIONS.md#recovery-set-by-deployment).

### Known gaps

- The k8s substrate is not yet at parity with the Docker Compose one.
- Fails closed with a clear error: **no BYOI/devcontainer image builds**, **no `local_dir`/host-path workspace mounts** (git-clone workspaces are fine);
  - only a local-directory source is refused, and therefore no host-directory staging either (a model provider's proxy-side credential injection is substrate-agnostic and works unchanged here).
- Accepted but not enforced, with a logged warning naming the run: **no per-pod PIDs limit** (set the node-level kubelet `podPidsLimit` as a cluster-wide backstop).
- That one is not a missing feature and will not close: the Pod API has no per-container maximum-pids resource to request, so there is nothing for the chart to set — see `resourceRequirements` in [`internal/runner/k8s/naming.go`](../../../internal/runner/k8s/naming.go).
- The kubelet setting is the only lever, and it is node-wide by design.
- Also **no in-sandbox DNS**: the agent's one nameserver is its proxy pod, which refuses every query, so only `wardyn-proxy` resolves hostnames, matching Compose's proxy-only egress. `AAAA` for its own name, `wardyn-proxy`, is not refused or recorded. Its `run.dns.query` rows are capped at 64 a second per proxy; excess rows, including folded repeats, are dropped and counted in the proxy's warning.
  - The ground-truth sensor is **opt-in, not a default**: `groundtruth.k8s.enabled` runs a DaemonSet that reads your Tetragon's export. [The page](../../../docs/operations/kubernetes-ground-truth.md) also has the recipe for joining another sensor by run.
  - **`replicas` stays 1 unless `ha.enabled` is set** (see [docs/OPERATIONS.md](../../../docs/OPERATIONS.md)'s "High availability").

- **Narrowed in 0.7.5, further in 0.8 (#164): `DiskMiB` now bounds an AUTONOMOUS (task-mode) run's writes to `/tmp`, its workdir `/home/agent/work`, and its toolchain cache root `/home/agent/.cache`.**
  - A run's `disk_mib` becomes the agent container's `resources.limits[ephemeral-storage]`
    - (with a small fixed 256Mi request, so scheduling is unchanged except that a node short on allocatable ephemeral storage can newly leave the pod Pending)
    - **and** the `sizeLimit` of three `emptyDir` volumes mounted on that container — `wardyn-tmp` at `/tmp`, `wardyn-work` at `/home/agent/work`, and `wardyn-cache` at `/home/agent/.cache`.
  - An autonomous run's commands run in an ephemeral container `Exec` attaches to the pod,
    - and the kubelet meters no part of an ephemeral container's writable layer: that is why 0.7.2's limit alone bound an idle container nothing writes in on such a run (0.7.4 disclosed it).
  - An `emptyDir` is metered as the pod's local ephemeral storage whichever container writes to it, and the ephemeral container inherits the main container's mounts verbatim.
  - It needs no new RBAC verb — volumes are a field on a pod spec the runner already creates.
  - **An INTERACTIVE run never calls `Exec` before an attach — its agent runs in the pod's own main container**, whose whole writable layer (`$HOME` and the toolchain caches included) the kubelet has metered against `disk_mib` since 0.7.2;
    - nothing below is outside the cap for that run shape.
- **Inside the cap, for an autonomous run:** the clone at its default destination and everything written under the workdir (the checked-out tree, `node_modules`, in-tree build output);
  - `/tmp` and the per-run CA files; and the Go and npm caches a build fills (`GOCACHE`, `GOTMPDIR`, `GOMODCACHE`, `npm_config_cache` all point under `/home/agent/.cache` — [`internal/api/runs_dispatch_mounts.go`](../../../internal/api/runs_dispatch_mounts.go)).
- **Outside it, for an autonomous run — this is a narrowing, not a close:** everything the agent writes anywhere else stays on the ephemeral container's unmetered layer.
  - That is the rest of `$HOME` — `/home/agent/go` (GOPATH itself is unmoved, so the installed tool binaries under its `bin/` stay reachable — only `GOMODCACHE` moved out) and `~/.cache/pip`, and the dotfiles (`~/.wardyn`, `~/.ssh`, `~/.claude`)
  - `/opt/rust`, and any authored `workspace_repos` or ephemeral-source target outside `/home/agent/work` (a target may legally sit at `/work`, `/workspace` or elsewhere under `/home/agent`).
  - Nothing is mounted at `/home/agent` itself on purpose: a volume there would shadow the baked `.bashrc` every agent image ships and swallow the reserved drive mount point `/home/agent/drive`.
  - `readOnlyRootFilesystem` would close the residual and is deliberately not set, because the agent legitimately writes those paths.
- **The cache volume starts cold:** an `emptyDir` mounted at `/home/agent/.cache` shadows the full image's pre-created `/home/agent/.cache/go-build` ([`deploy/images/full/Dockerfile`](../../images/full/Dockerfile)), so the Go build cache is rebuilt from empty.
  - The mount is writable without `FSGroup`: the kubelet creates an `emptyDir` root-owned but `0777`, the same mode `/tmp` and `/home/agent/work` have been written through by the uid-1000 agent since 0.7.5.
  - `test/conformance`'s `ephemeralFillTargets` "Cache" target writes it against a real cluster.
- Each volume AND their sum are capped at `disk_mib`:
  - the kubelet counts `emptyDir` usage toward the pod's `ephemeral-storage` total as well, so a pod with the run's shape writing 40Mi into each volume of a 64Mi run is still evicted (`Pod ephemeral local storage usage exceeds the total limit of containers 64Mi.`).
- Still a real cap and still not a quota: the kubelet measures periodically, so a burst between two measurements can overshoot, in-flight work is lost, and the agent never sees `ENOSPC`.
- A deployment that sets no `storage.ephemeral.default_disk_mib` still leaves node-level eviction as the only bound on a run that asked for nothing.
- **Upgrading:** if you set `disk_mib` / `storage.ephemeral.default_disk_mib` on Kubernetes, size it for the clone plus installs first — until 0.7.5 it did not bind an autonomous run's agent; from 0.7.5 it evicts.
- An interactive run's agent has been bound since 0.7.2; size for its caches too.
- An eviction is a kill path nothing in Wardyn is on, so the run's SIBLINGS — the proxy pod, still running with its resolved upstream credentials,
  - and the per-run Secret holding the run token, the MITM CA key and any injected git token — are reclaimed by the control plane's orphan sweep rather than by the run's own teardown.
- That sweep now covers this substrate too (it previously existed only on the Docker driver, and was a silent no-op here).
- It fires on boot and on its cadence after, once the run is past its dispatch grace, and never touches a user drive's claim.
- **0.7.4 adds exactly one verb to that Role: `list` on `networkpolicies`.**
  - Keying the sweep on pods alone left a run whose agent AND proxy pods are BOTH gone — a deleted node takes them together — unreachable, so its per-run Secret survived permanently.
  - The Secret is found WITHOUT being listed:
    - a NetworkPolicy carries no credential, and the substrate orders the objects so both policies strictly outlive the Secret (created before it, deleted after it),
    - which makes the run-id label on a surviving policy a complete key for a surviving Secret.
  - The reclaim itself is the label-scoped `deletecollection` the Role has always had.
  - **No Secret-body read verb is granted in any configuration** — `list` on `secrets` would be namespace-wide plaintext read of every Secret, the control plane's own included when `k8s.runsNamespace` is unset.
  - **If you write the Role yourself (`k8s.rbac.create=false`), add `networkpolicies: list` on upgrade.**
  - You are not required to: that list is best-effort, so a Role without it logs one warning and keeps doing everything it did in 0.7.3 — you simply do not get the both-pods-gone reclaim.
  - See the comment block at the top of [`templates/rbac.yaml`](templates/rbac.yaml).
  - The two policies are therefore the ONLY key to a surviving Secret:
  - delete a run's NetworkPolicies out of band (an operator cleanup, a policy-as-code pruner) and its Secret becomes unreachable to the sweep until the run's own teardown or a manual `kubectl delete secret -l wardyn.run-id=<id>`.
- **Not a chart value: the org's provider policy.**
  - `workspace_providers` and `agent_providers` — which git hosts a run may clone from, which agents this deployment offers, and the ephemeral/drive storage ceilings — live on `SiteConfig`, written through `PUT /api/v1/workspace-providers` / `/agent-providers` or `PUT /site-config`, never through `values.yaml`.
  - They are org policy an admin changes as often as the org's forge list does,
  - and they must be identical on the cluster and on the MDM-managed laptops beside it, so a helm upgrade is the wrong write path.
  - See [docs/OPERATIONS.md](../../../docs/OPERATIONS.md)'s "Who writes the provider policy: console vs CLI/MDM".
- Full detail, including the exact code each claim above is checked against: [`docs/OPERATIONS.md`](../../../docs/OPERATIONS.md)'s "Kubernetes: known gaps" section.
- What *is* proven, and what the gaps above are measured against: Wardyn ships exactly two deployment paths — `deploy/compose` and this chart — and both run sandboxes.
- CI proves the chart renders (`helm-lint`), boots to a healthy control plane on a real cluster, AND (the k8s runner substrate, `internal/runner/k8s`) actually creates a confined sandbox there, conformance-tested on a NetworkPolicy-enforcing cluster (kind + Calico).

## Console Ingress

- `ingress.*` fronts the console's `http` port only (API + UI + `/healthz`) — never `ssh` (TCP, not HTTP-routable) or `ui` (needs its own hostname, see [UI sandbox gateway](#ui-sandbox-gateway) below).
- Off by default, since every cluster's ingress controller / class / TLS story differs too much for the chart to guess a working default:

```yaml
ingress:
  enabled: true
  className: nginx
  annotations:
    # The setup connectivity probe is one request of up to 90s; ingress-nginx
    # times reads out at 60s by default, which turns the verdict into a 504.
    nginx.ingress.kubernetes.io/proxy-read-timeout: "120" # or 530 if this ingress serves the egress edit
    # The egress edit request (PATCH /api/v1/runs/{id}/egress), counted from wardynd's own
    # time limits, can take up to 8 minutes (480s); a stalled database read at sign-in,
    # when the run is first read or at the audit write is not counted. Set a proxy read
    # timeout of at least 530s for it; a shorter one can return 504 to the caller while
    # the edit continues.
  hosts:
    - host: wardyn.example.com
      paths:
        - path: /
          pathType: Prefix
  tls:
    - hosts: ["wardyn.example.com"]
      secretName: wardyn-tls
```

- The chart refuses to render `ingress.enabled: true` with no `ingress.hosts` — an Ingress with no rules routes nothing.
- Gateway API's `HTTPRoute` is deliberately not offered yet: this chart's CI has no Gateway controller to render it against, and an untested template is worse than none.
- Managed laptops (`deploy/desktop`, the `m'` member-mode envelope) enrol against this same control plane over this Ingress: `POST /api/v1/devices/enrol` is the anonymous endpoint a device's first boot calls with its MDM-minted enrolment token,
  - so it has to be reachable through whatever `ingress.hosts` name you set above — there is no separate device listener or port to open.

## Default policy

- `defaultPolicy` bakes an operator-chosen policy into a ConfigMap and mounts it read-only, wiring `WARDYN_DEFAULT_POLICY` at `/etc/wardyn/default-policy/policy.json` —
  - an alternative to picking among the image's own bundled policies (see [Installation](#installation)) for a cluster that wants a specific floor (confinement class, egress allowlist, approval mode) enforced from day one instead of per-operator convention.

> [!WARNING]
> **Watch the confinement floor.**
> `min_confinement_class` in the policy JSON is a hard floor.
> CC1 ships enforceable out of the box, but CC2/CC3 stay *unadvertised* until you also pin `k8s.runtimeClasses.CC2`/`.CC3` to an actual RuntimeClass (see [Kubernetes runner substrate](#kubernetes-runner-substrate-k8senabled) above).

- Bake a policy that floors at CC2 without also pinning `k8s.runtimeClasses.CC2`, and every run on this default is refused before it launches — silently from the chart's point of view, since the render still succeeds.
- [`examples/policies/demo.json`](../../../examples/policies/demo.json) (CC1) is the safe reference: it works unmodified on any cluster.

```bash
helm upgrade --install wardyn ./deploy/helm/wardyn -n wardyn \
  --set-file defaultPolicy=examples/policies/demo.json \
  ...
```

- `--set-file` round-trips the file's bytes unchanged — a nested YAML map under `defaultPolicy` would invite a partial override silently merging under `--reuse-values` instead of replacing the whole document, so the chart takes JSON text instead.
- An operator-set `env.WARDYN_DEFAULT_POLICY` always wins over the ConfigMap-backed path (the chart omits its own entry when `env.WARDYN_DEFAULT_POLICY` is set, same as `WARDYN_RECORDING_DIR`/ `WARDYN_AUDIT_SPOOL`, see [Values](#values) below).

## Control-plane to proxy TLS

- Every run's proxy resolves credential values from wardynd, so that hop is TLS.
- The chart renders `WARDYN_CONTROL_PLANE_URL` as `https://<release>.<namespace>.svc.<k8s.clusterDomain>:<service.internalPort>` (`k8s.clusterDomain` defaults to `cluster.local`) and passes `-internal-listen=:<service.internalPort>` (default 8443).
- The certificate comes from wardynd's **own** internal CA, minted on first boot into its secret store (age-encrypted in Postgres, beside the signing key) and kept across restarts and upgrades —
  - so there is no CA Secret, no cert-manager dependency and nothing to rotate by hand, and a GitOps render (`helm template`, Argo CD, Flux) cannot churn it the way a chart-generated certificate would.
- Each proxy gets the CA certificate in its sealed per-run Secret and trusts it alone.
- `/healthz` reports `"proxy_hop_tls": true`.
- `service.internalPort` must differ from the other wardynd ports (the render refuses a collision).
- Never route it through an Ingress.
- Its NetworkPolicy rule admits only this namespace and `k8s.runsNamespace` — the peers you add to `networkPolicy.ingress.from` for the console (an ingress controller, a scraper) are not granted it.
- If a cluster-wide policy outside this chart (a baseline default-deny, a mesh authorization policy) restricts pod-to-pod ports, allow the runs namespace to reach wardynd on this port.
- Details, the per-shape table and rotation: [docs/OPERATIONS.md § Control-plane to proxy TLS](../../../docs/OPERATIONS.md#control-plane-to-proxy-tls).

## Key domains

- `kek.domains` declares key domains: tenants of the key service.
- Each is a name (`a-z`, `0-9` and `-`, never `default`, which is the credential key) mapped to a Transit key and an optional Vault role, or to a Key Vault key pair and an optional client id.
- The chart renders the map to a ConfigMap, mounts it read-only and sets `WARDYN_KEY_DOMAINS_FILE`;
  - a render refuses a bad name or a value that is not exactly one `transit` or `azurekv`, and `wardynd` proves every key at boot.

```yaml
kek:
  provider: transit
  principalKeys: "on"
  transit: {key: wardyn-credentials}
  domains:
    acme:
      transit: {key: acme-keys, role: wardyn-acme}
    beta:
      azurekv:
        key: https://beta.vault.azure.net/keys/wrap
        signingKey: https://beta.vault.azure.net/keys/sign
  # An azurekv domain shares the Entra identity below, so it needs these too.
secretStore:
  azure:
    tenantId: 00000000-0000-0000-0000-000000000000
    clientId: 00000000-0000-0000-0000-000000000000
```

- The people in a domain are chosen by API, not by the chart: `PUT /api/v1/key-domains/assignments/{subject_type}/{subject}` (security tier) for a user, a group or everyone.
- A domain's Vault `role` needs `secretStore.vault.auth` set to `kubernetes` and must differ from `secretStore.vault.role` and `rolePlatform`; a domain with no role is reached as the credential role.
- A domain's Transit key must be its own, not the credential key or the platform key.
- Never remove a domain while a live key names it: boot refuses, and the remedy is in [docs/operations/secrets-and-keys.md "Offboarding a key domain"](../../../docs/operations/secrets-and-keys.md#offboarding-a-key-domain).
- A change to `kek.domains` rolls the pod.

## Corporate CA trust

- `trustedCA` bakes a PEM bundle of additional trusted roots into a ConfigMap
  - (a certificate is public, so — unlike `defaultPolicy`'s sibling knobs that touch real secrets — no Secret is involved)
  - and mounts it read-only, wiring `WARDYN_TRUSTED_CA_FILE` at `/etc/wardyn/trusted-ca/ca.pem`.
- Set it when this cluster's egress passes through a TLS-inspecting corporate middlebox: without it, `wardynd`'s own outbound TLS (OIDC discovery, the GitHub App transport, the audit webhook sink), the `wardyn-proxy` sidecar's forwarding transport,
  - and every sandbox's own TLS clients on a passthrough CONNECT tunnel all fail certificate verification against that middlebox.
- It never widens what a proxy trusts for its calls to wardynd (see above).

```bash
helm upgrade --install wardyn ./deploy/helm/wardyn -n wardyn \
  --set-file trustedCA=/path/to/corp-ca.pem \
  ...
```

- Additive to the system roots, read once at `wardynd` boot — an unparseable bundle refuses boot naming the var rather than silently keeping a narrower trust set (see [docs/ENV.md](../../../docs/ENV.md) and [docs/OPERATIONS.md § Network](../../../docs/OPERATIONS.md#network-upstream-proxy-and-egress-redirects)).
- **Named ceiling**: a BYOI base image missing every system CA-bundle path loses public trust for OpenSSL-shaped sandbox clients once this is set — see [docs/adoption/corp-image-authoring.md](../../../docs/adoption/corp-image-authoring.md).
- An operator-set `env.WARDYN_TRUSTED_CA_FILE` always wins over the ConfigMap-backed path, same as `env.WARDYN_DEFAULT_POLICY` above —
  - the escape hatch for a CA delivered your own way (e.g. `extraEnv` + `secretKeyRef` pointing `WARDYN_TRUSTED_CA_FILE` at a path a volume you wire yourself mounts, rather than this chart's own ConfigMap).

## Site-config seed

- The upstream proxy, its bypass list and the internal hosts live only in the database's site-config row, so a wiped or rebuilt database comes back without them.
- `siteConfigSeed` keeps them in your values file (in Git), renders them as JSON into a ConfigMap, mounts it read-only and wires `WARDYN_SITE_CONFIG_SEED_FILE` at `/etc/wardyn/site-config-seed/seed.json`:

```yaml
siteConfigSeed:
  upstream_proxy_secret_ref: corp-proxy
  upstream_proxy_no_proxy: [".corp.internal"]
  internal_hosts:
    - host_suffix: git.corp.internal
      cidrs: ["10.0.0.0/8"]
```

- At boot `wardynd` writes each setting the database does not have and never overwrites one it does; a different value logs a warning and shows a `site_config_seed` info row on `/setup/status` saying the database value is in effect.
- To remove a seeded setting, remove it here: clearing it in the console lasts until the next restart.
- Any key other than `upstream_proxy_url`, `upstream_proxy_secret_ref`, `upstream_proxy_no_proxy` and `internal_hosts` refuses boot.
- **Use `upstream_proxy_secret_ref`, never a credentialed `upstream_proxy_url`** (one with `user:pass@` refuses boot).
- The seed restores the reference, not the secret:
  - with the default Postgres secret store a wiped database loses the proxy credential too, so after a rebuild an admin re-creates that secret (or the estate keeps it in an external secret store).
- Until then the `site_config` row of `/setup/status` warns that a referenced secret is not set.
- An operator-set `env.WARDYN_SITE_CONFIG_SEED_FILE` wins over the ConfigMap-backed path.
- See [docs/OPERATIONS.md § Network](../../../docs/OPERATIONS.md#network-upstream-proxy-and-egress-redirects).

## Daemon egress proxy

- `WARDYN_DAEMON_PROXY_URL` (plain) and `WARDYN_DAEMON_PROXY_SECRET` (a file holding a proxy URL that may embed `user:pass@`) route `wardynd`'s own outbound calls — OIDC discovery/JWKS, audit webhooks, GitHub App token minting, AWS SSO renewal, Entra directory sync —
  - through a forward proxy; see [docs/ENV.md](../../../docs/ENV.md).
- The plain form is `env.WARDYN_DAEMON_PROXY_URL`; for the credentialed form, `daemonProxySecret.existingSecret` mounts a Secret **you manage** (this chart never creates or reads it) read-only and wires `WARDYN_DAEMON_PROXY_SECRET` at the mounted path:

```bash
kubectl create secret generic wardyn-daemon-proxy -n wardyn \
  --from-literal=proxy-url='http://user:pass@proxy.corp.example:3128'
helm upgrade --install wardyn ./deploy/helm/wardyn -n wardyn \
  --set daemonProxySecret.existingSecret=wardyn-daemon-proxy \
  ...
```

- `existingSecretKey` (default `proxy-url`) names the key inside it.
- `defaultMode` (default `0440`, octal) is a chart-render-time default, not a boot-time guarantee — `wardynd`'s own `daemonProxySecretMode` rule ([`cmd/wardynd/daemon_proxy.go`](../../../cmd/wardynd/daemon_proxy.go)) independently refuses only a group- or world-**writable** file at boot,
  - and refuses **other**-readable only when the file is owned by `wardynd`'s own non-root uid.
- A Kubernetes Secret volume is always root-owned, never `wardynd`'s uid, so that second refusal never fires here: `0440`, `0400` and even a wider `0644`/`0444` all boot.
- Under this chart's own `podSecurityContext.fsGroup` the kubelet additionally ORs in group-read regardless of `defaultMode`, so `0400` and `0440` are the SAME mode `wardynd` actually opens (`0440`) — `0400` only differs without an `fsGroup` of your own.
- An operator-set `env.WARDYN_DAEMON_PROXY_SECRET` always wins over the Secret-backed path — the escape hatch for a Vault Agent / CSI shape via `extraVolumes` instead.
- Setting both `daemonProxySecret.existingSecret` and a `WARDYN_DAEMON_PROXY_URL` renders fine, but `wardynd` itself refuses to boot on it: the two name one proxy two different ways.

## Split SSH exposure

- `ssh.enabled` adds an SSH port to wardynd's EXISTING Service (no second Service object), so by default SSH shares whatever exposure HTTP has (`service.type`, `networkPolicy.ingress.from`). Run pods are excluded from the same-namespace peers for the SSH port.
- To expose SSH differently — e.g. its own `LoadBalancer` while HTTP stays internal `ClusterIP` — bring your own minimal Service targeting the same pods:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: wardyn-ssh
spec:
  type: LoadBalancer
  selector:
    app.kubernetes.io/name: wardyn
    app.kubernetes.io/instance: wardyn
  ports:
    - name: ssh
      port: 22
      targetPort: ssh
```

- `targetPort: ssh` matches the Deployment's named containerPort (`ssh.port`, default `2222`) regardless of what port your own Service exposes it on.
- See [docs/SSH.md](../../../docs/SSH.md) for the SSH gateway itself (what it does once traffic reaches it, session semantics, client setup).

## SSH on a 443-only estate

- When the only way in is port 443, terminated by a TLS-terminating listener such as an Istio ingress gateway,
  - each person's `ssh` wraps SSH in TLS through `ssh.proxyCommand` (`WARDYN_SSH_PROXY_COMMAND`, rendered verbatim and shown by the run-detail card and `wardyn run ssh`),
  - and the listener unwraps it onto the Service's `ssh` port.
- The chart ships no Istio template: `extraObjects` renders your Gateway and VirtualService with the release, each through `tpl`.

```yaml
ssh:
  enabled: true
  advertiseHost: ssh.example.com   # the listener's own hostname for SSH
  proxyCommand: openssl s_client -quiet -verify_return_error -verify_hostname %h -connect %h:443 -servername %h

networkPolicy:
  ingress:
    from:
      - podSelector: {}            # keep the same-namespace default peer
      - namespaceSelector:         # and admit the ingress gateway's namespace
          matchLabels:
            kubernetes.io/metadata.name: istio-ingress

extraObjects:
  - apiVersion: networking.istio.io/v1
    kind: Gateway
    metadata:
      name: wardyn-ssh
      namespace: istio-ingress     # the gateway pods' namespace
    spec:
      selector:
        istio: ingressgateway      # your ingress gateway pods' labels
      servers:
        - port:
            number: 443
            name: tls-wardyn-ssh
            protocol: TLS          # never HTTPS: it attaches an HTTP filter and breaks SSH
          tls:
            mode: SIMPLE
            credentialName: wardyn-ssh-tls   # a kubernetes.io/tls Secret in the gateway pods' namespace
          hosts:
            - ssh.example.com
  - apiVersion: networking.istio.io/v1
    kind: VirtualService
    metadata:
      name: wardyn-ssh
    spec:
      hosts:
        - ssh.example.com
      gateways:
        - istio-ingress/wardyn-ssh
      tcp:
        - match:
            - port: 443
          route:
            - destination:
                host: '{{ include "wardyn.fullname" . }}.{{ .Release.Namespace }}.svc.cluster.local'
                port:
                  # Keep ssh.port above 1023: the gateway listens on 443 and
                  # forwards to it. wardynd runs non-root with every capability
                  # dropped, and on a runtime that does not allow unprivileged
                  # low ports (the default before containerd 2.0) a lower port
                  # rolls out Ready with no SSH listener behind it.
                  number: 2222     # ssh.port
```

- `istio-ingress` here is the estate's own gateway namespace, where the Gateway sits beside the gateway pods.
- Your Helm identity needs rights to create Istio Gateways in that namespace, and the namespace must already exist.
- The `networkPolicy.ingress.from` peer list also applies to the console `http` rule, so the gateway namespace can reach the console port too; a `podSelector` for the gateway pods on that peer narrows it.
- `-verify_hostname %h` is what checks the certificate names the host (`-servername` only sends SNI); add `-CAfile <path>` when the listener's certificate is not publicly trusted.
- Port 443 is written out because `%p` is the advertised SSH port.
- Host keys are unaffected, audit source IPs become the gateway's, and the browser terminal and `wardyn attach` need none of this.
- The full recipe, with the reasons, is in [SSH on a 443-only estate](../../../docs/operations/ssh-443-only.md).

## Scraping `/metrics` through the NetworkPolicy

- `GET /metrics` needs the admin bearer token ([docs/operations/monitoring.md](../../../docs/operations/monitoring.md)) — and on Kubernetes it also needs a route.
- The chart's default-deny NetworkPolicy admits **this namespace only**, so a Prometheus running in a `monitoring` namespace is dropped before it reaches wardynd, which is indistinguishable from a target that is down.
- `networkPolicy.ingress.from` **REPLACES** that same-namespace default rather than adding to it, so name every peer that must reach the pod:

```yaml
networkPolicy:
  ingress:
    from:
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: ingress-nginx}
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}

podAnnotations:
  prometheus.io/scrape: "true"
```

- [`ci/all-on-values.yaml`](ci/all-on-values.yaml) renders exactly that pair.
- A stock Prometheus needs the annotation plus the peer above and a bearer token of its own.
- A cluster running the Prometheus Operator can use the opt-in ServiceMonitor below instead.

## Scraping `/metrics` with a ServiceMonitor

- `metrics.serviceMonitor.enabled=true` renders one `monitoring.coreos.com/v1` `ServiceMonitor`.
- It selects this chart's Service, scrapes the named `http` port at `/metrics` under `basePath`, and sends the Secret you name as the bearer credential.
- With wardynd's own TLS (`WARDYN_TLS_CERT` and `WARDYN_TLS_KEY`) the endpoint sets `scheme: https`.
  - Set `metrics.serviceMonitor.tlsConfig` (`ca`, `serverName`) to what verifies that certificate, or the target stays down on a certificate error.
- It is off by default, it renders on the flag alone (no `.Capabilities` gate, so offline and GitOps renders carry it),
- and the chart never creates the Secret: a Secret built from values would put an admin credential in the Helm release history.

```yaml
metrics:
  serviceMonitor:
    enabled: true
    bearerTokenSecret:
      name: wardyn-scrape   # a Secret in THIS release's namespace
      key: token
    labels:
      release: prometheus   # must match the Prometheus serviceMonitorSelector
    interval: 30s           # optional
```

- The credential is emitted as `endpoints[].authorization.credentials` with type `Bearer`, the field the `monitoring.coreos.com/v1` API documents for it.
- The older `bearerTokenSecret` endpoint field is deprecated there and is not used.
- A ServiceMonitor resolves secret references in its own namespace, so a Secret created anywhere but the release namespace fails at scrape time as "target down".

> [!WARNING]
> **The scrape credential carries full admin authority.**
> `GET /metrics` is gated by `requireOperator` ([`internal/api/routes.go`](../../../internal/api/routes.go)), the same gate as the rest of the operator API, and there is no narrower metrics-reader token class yet (a follow-up).
> The Prometheus Operator copies the credential into the Prometheus configuration Secret and into the Prometheus pod, in the Prometheus namespace.

- Everyone with Secret read or `exec` there, and the Operator's ServiceAccount, therefore holds admin authority over the Wardyn API.
- Treat the Prometheus namespace as part of the admin trust boundary.

- **Mint a dedicated credential, never the shared admin token.**
  - Use a dedicated admin identity that exists only for scraping, and mint a personal API token for it ([docs/OPERATIONS.md](../../../docs/OPERATIONS.md), "Per-user API tokens: stop sharing the admin token"):
    - sign in as that identity in admin mode and mint the token from its own session (`POST /api/v1/me/tokens`; a token cannot mint a token, and member mode refuses the mint),
    - with a `ttl_seconds` no longer than `WARDYN_API_TOKEN_MAX_TTL` allows.
  - Then create the Secret in the release namespace:

```bash
kubectl -n <release-namespace> create secret generic wardyn-scrape \
  --from-literal=token="$WARDYN_SCRAPE_TOKEN"
```

- Never put `auth.adminToken` in it.
- A leaked scrape credential is then revoked by deleting that one token (`DELETE /api/v1/tokens/{id}`), without rotating the deployment-wide admin token.
- **The scrape stops on its own, and you rotate the Secret.**
  - A personal token stops authenticating at its expiry (`WARDYN_API_TOKEN_MAX_TTL`, see [docs/ENV.md](../../../docs/ENV.md)).
  - With `WARDYN_ROLE_STAMP_TTL` set, a token whose role stamp is older is refused `401` `role_stamp_stale` until its owner signs in again.
  - Each of these makes the target go down until the Secret holds a fresh token, so put the rotation on a calendar shorter than both.
- **Two selectors must match, or the target never appears.**
  - `networkPolicy.ingress.from` must admit the Prometheus namespace (see the previous section: it replaces the same-namespace default), and `metrics.serviceMonitor.labels` must match the Prometheus `serviceMonitorSelector`.

## Scraping `/metrics` without a credential

- `metrics.listener.enabled=true` turns on wardynd's dedicated metrics listener (`WARDYN_METRICS_LISTEN`) for a Prometheus that scrapes pods by annotation and sends no bearer token.
- It is off by default.
- On that port wardynd serves `GET /metrics` in plain HTTP with **no credential**, and a `404` for everything else.

```yaml
metrics:
  listener:
    enabled: true
    port: 9464          # default; must differ from every other wardynd port
    from:               # replaces the default peer (see below)
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}
        podSelector:
          matchLabels: {app.kubernetes.io/name: prometheus}
```

- What the chart renders:
  - a container port named `metrics` that is **not** on the Service, so nothing reaches it through the Service or an Ingress; scrape the pod;
  - the `prometheus.io/scrape: "true"`, `prometheus.io/port` and `prometheus.io/path: /metrics` pod annotations. A key you set in `podAnnotations` wins over the chart's;
  - its own NetworkPolicy ingress rule for that port. The default peer is pods in this namespace that are not run pods (`wardyn.managed` absent). `metrics.listener.from` replaces it. `networkPolicy.ingress.from` never applies to this port, and a peer with an empty `namespaceSelector` and no `podSelector` is refused at render.
- `/metrics` on the `http` port keeps its operator gate, and the ServiceMonitor above keeps scraping that one with its bearer Secret.
- The two routes serve the same body.
- **Anyone who reaches the port reads the body:** fleet and capacity counts, approval decisions, credential-mint and sign-in-renewal outcomes, and your approval-notification channel ids.
- No label carries a person or run identifier ([`threatmodel/THREAT-MODEL.md`](../../../threatmodel/THREAT-MODEL.md), "The unauthenticated metrics listener", lists them all).
- With `networkPolicy.enabled=false` the port is open to the whole pod network.

## UI sandbox gateway

- `uiSandbox.enabled` relays one policy-declared loopback port inside a run's sandbox — a code editor, a dev server — to a browser ([docs/UI-SANDBOXES.md](../../../docs/UI-SANDBOXES.md)).
- It adds a port to the SAME Service/Deployment, and it is off by default.
- **It needs its own hostname.**
  - What the gateway serves is the sandbox's own HTML and JavaScript.
  - On the console's origin that code could read the console's session and drive every admin action the operator can —
    - so `wardynd` refuses to boot when the two *bind addresses* are equal, and `uiSandbox.ingress` refuses a host `ingress.hosts` routes for the console. Without it, keeping the hostnames apart is on you.
  - A single ingress hostname routing `/` to the console and something else to the gateway re-creates exactly the shared origin the second listener exists to prevent.
- **Set a per-run origin.** Without `originTemplate` every run's apps share one browser origin, published residual #18 in the threat model. With SSO the chart refuses that; without SSO it renders and prints a warning. `acceptSharedOrigin: true` accepts the shared origin either way.
- **`uiSandbox.ingress` renders its Ingress**, apart from `ingress.*`: the `advertiseURL` host and the wildcard host the `originTemplate` needs, both to the `ui` port.

```yaml
uiSandbox:
  enabled: true
  port: 8081
  # A DIFFERENT hostname than the console's, with a certificate that covers it.
  advertiseURL: https://wardyn-ui.example.com
  # Strongly preferred: one origin per run (wildcard DNS and a wildcard
  # certificate). {run} sits in the first host label, so one wildcard host
  # covers every run.
  originTemplate: https://run-{run}.ui.example.com
  ingress:
    enabled: true
    className: nginx
    # Your secret, covering both hosts. Use the same backend-protocol
    # annotation as your console Ingress.
    tls:
      - hosts: ["wardyn-ui.example.com", "*.ui.example.com"]
        secretName: wardyn-ui-sandbox-tls
```

| What | Who provides it |
|---|---|
| The Ingress for both hosts | The chart, with `uiSandbox.ingress.enabled` |
| DNS for `wardyn-ui.example.com` and `*.ui.example.com` | You |
| The certificate covering both | You, as the secret `tls` names |
| `ui_apps` in policy and the launcher in the image | The run's policy and image |

- `ingress.*` above still targets the console's `http` port only, never `ui`.
- Without `uiSandbox.ingress`, route the `ui` port yourself, with the same two hosts.
- The gateway relays WebSockets (a browser IDE needs them), so an ingress controller in front of it must not buffer or strip the `101` upgrade.
- Runs still have to declare `ui_apps` in policy ([docs/POLICIES.md](../../../docs/POLICIES.md)) and run an image that ships the matching `/usr/local/bin/wardyn-ui-<name>` launcher — enabling the gateway on its own opens nothing.

> [!NOTE]
> **Published with every release since 0.8.0.**
> [`release.yml`'s](../../../.github/workflows/release.yml) publish matrix includes `agent-vscode` and `agent-novnc` (`ghcr.io/cjohnstoniv/agent-vscode`, `ghcr.io/cjohnstoniv/agent-novnc`, #141) — both build `FROM` the `agent-base` image that same run just pushed, never from the unpublished `agent-claude-code`.

- To run your own build instead, push the UI image to a registry your nodes can pull and pin it in `WARDYN_AGENT_IMAGES` or per-run.

### What is actually proven on Kubernetes

- The relay is not a new network path: it is `Runner.ExecStream` carrying bytes to a port the sandbox is already listening on inside its own netns,
  - so on this substrate it needs **no NetworkPolicy change and no new Pod ingress**.
- That claim is gated, not asserted — `test/conformance`'s `ExecStreamLoopbackRelay` case dials an in-sandbox loopback listener over `ExecStream` and reads the response back with stdin still open
  - (the full-duplex behavior an editor's WebSocket needs), and it runs on **both** substrates:
  - `make test-conformance-docker` and `make test-conformance-k8s` against a real kind + Calico cluster.
- What is **not** run on Kubernetes is the browser-level lane.
- The live e2e (`make test-e2e-ui-sandbox`) drives a real ticket → cookie → code-server HTML round trip, the `ui.*` audit rows, the 403s and the header strips —
  - and it brings up a **compose** stack to do it.
- There is no k8s equivalent and the script does not pretend otherwise: it is Docker-gated and self-skips without `WARDYN_TEST_DOCKER=1`.
- The gap is the harness, not the substrate —
  - the parity case above covers the one layer that differs between them, and everything the live e2e adds (tickets, cookies, header hygiene, the audit trail) is substrate-independent control-plane code.
- So on Kubernetes, treat the transport as proven and the *deployment* shape — your ingress, your hostname split, your TLS — as the part only your own smoke test can confirm.
- Open one app, and check that the relayed page's origin is not the console's.

## Values

- See `values.yaml` for all options. Key settings:
- `image.repository` / `image.tag`: wardynd container image.
  - The defaults resolve to a real image once `Chart.yaml`'s `appVersion` has been released (see the callout at the top) — override both for a locally built image or an unreleased commit.
  - `image.tag` empty => `.Chart.AppVersion`.
  - The published `ghcr.io/cjohnstoniv/wardynd-fips` takes the same tags.
- `image.pullSecrets`: list of `{name: ...}` pull secrets for a private registry
- `ingress.*`: optional Ingress for the console, off by default — see [Console Ingress](#console-ingress) above.
- `postgres.dsn.secretRef.name`: existing Secret holding the DSN under `postgres.dsn.key` (empty => inline mode)
- `postgres.dsn.value`: inline DSN (inline mode only)
- `auth.adminToken.secretRef.name` / `auth.adminToken.value`: admin bearer token, external Secret or inline demo.
  - **One of these (or `env.WARDYN_OIDC_ISSUER`) is required** — the chart fails the render otherwise, and an empty string does not count as set for either variable.
  - `env.WARDYN_OIDC_ISSUER` **on its own is refused at render too**: wardynd will not boot with OIDC configured and an empty operator list, so the chart refuses the combination rather than letting it apply cleanly and then crash-loop.
  - Set one of `env.WARDYN_OIDC_OPERATOR_EMAILS`, `env.WARDYN_OIDC_ROLE_MAP`, or `env.WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST=true` (that last only if every signed-in human should really be admin-equivalent).
  - `extraEnv` entries count for all of these, `valueFrom` ones included.
- `secrets.ageKey` / `secrets.ageKeyFromSecret`: secret-store age identity (empty => wardynd self-generates an ephemeral key).
  - `ageKey` is inline-mode only; with an external DSN Secret, put `age-key` in it and set `ageKeyFromSecret=true`.
  - **One of these is REQUIRED against any real (non-inline) Postgres — the chart refuses to render otherwise**, even for a quick trial:
    - an ephemeral key does not survive a pod restart, and wardynd's own first-boot secret-store entries (e.g. its internal signing key) are written under whatever key that first boot generated —
    - the NEXT boot generates a different one, can no longer decrypt them, and the pod crash-loops forever.
- `secrets.ageKeySecretRef.name` / `.key`: age identity from a SEPARATE, chart-unmanaged Secret — for an operator-owned Secret (e.g. one a Postgres operator manages that would reject an extra `age-key` key added to it) that isn't `postgres.dsn`'s own.
  - Counts as wired for the refusal above.
  - Mutually exclusive with `ageKeyFromSecret`/`ageKey` — the chart refuses a render naming two sources.
- `secrets.allowEphemeralAgeKey`: override for the refusal above, the same acknowledge-the-ceiling shape as `k8s.allowRunsInReleaseNamespace`.
  - Default `false`.
- `scim.*`: leaver deprovisioning over SCIM, off by default — see [Leaver deprovisioning (SCIM)](#leaver-deprovisioning-scim) above.
- `defaultPolicy`: JSON text baking a default policy into a ConfigMap, mounted read-only — see [Default policy](#default-policy) above.
  - Empty (default) => no ConfigMap, image's own baked default applies.
- `trustedCA`: PEM text baking a corporate CA bundle into a ConfigMap, mounted read-only — see [Corporate CA trust](#corporate-ca-trust) above.
  - Empty (default) => no ConfigMap, system roots only.
- `imageAdmission.registryAuthSecret`: optional name of an existing `kubernetes.io/dockerconfigjson` Secret (often the one `k8s.imagePullSecret` names), mounted read-only into wardynd with `WARDYN_REGISTRY_AUTH_FILE` pointing at it, so image signature checks can read private registries. Unset (default): nothing mounted, registries are read anonymously. Wardyn never creates the Secret or calls the Secrets API; an `env.WARDYN_REGISTRY_AUTH_FILE` wins. See [image signature checks](../../../docs/operations/image-signature-checks.md).
- `imageAdmission.azureWorkloadIdentity`: `true` gives the pod its workload identity from `secretStore.azure.tenantId` and `clientId` without Key Vault, so the proxy image proof can read `k8s.proxyImage` on `<name>.azurecr.io` when `registryAuthSecret` has no entry for it. A Key Vault workload-identity install does that already, even with `false`. Default `false`.
- `imageAdmission.azureWorkloadIdentityRegistries`: `<name>.azurecr.io` registries (no port) that image signature checks read with the pod's workload identity when `registryAuthSecret` has no entry. Sets `WARDYN_REGISTRY_ACR_IDENTITY_HOSTS`; needs the identity (`azureWorkloadIdentity`, or Key Vault workload identity) and AcrPull on each. Default empty.
- `kek.domains`: a map from key-domain name to `transit: {key, role}` or `azurekv: {key, signingKey, clientId}`, rendered to a ConfigMap and mounted read-only as `WARDYN_KEY_DOMAINS_FILE` — see [Key domains](#key-domains) above.
  - Empty (default) => no ConfigMap, every principal key under the credential key.
- `awsSSOProxyInject`: `"on"` or empty. `"off"`, `"false"`, `"0"` were removed in 0.10.0 and `wardynd` refuses to start on them — see [docs/OPERATIONS.md "Removed in 0.10.0"](../../../docs/OPERATIONS.md#removed-in-0100).
  - Empty (default) => no named env entry rendered, wardynd's own default (`on`) applies.
- `readinessProbe.path`: readiness probe path, default `/healthz`. `/readyz` adds a 3-second Postgres ping, so the pod leaves the Service while Postgres does not answer; liveness and startup stay on `/healthz` regardless.
  - `/readyz` is served from 0.6.0 on: do not set it with an `image.tag` pinned at or below `0.5.0`, which serves none. See [Installation](#installation) for what that failure looks like.
- `basePath`: serve the console, API, sign-in and health endpoints under a sub-path behind a reverse proxy (`WARDYN_BASE_PATH`, e.g. `/wardyn`).
  - The three probes move under it (`readinessProbe.path` stays relative to it), and so must `WARDYN_OIDC_REDIRECT_URL`.
  - Empty (default) => the host root.
  - See [docs/OPERATIONS.md "Serving the console under a sub-path"](../../../docs/OPERATIONS.md#serving-the-console-under-a-sub-path).
- `env`: extra `WARDYN_*` env (OIDC issuer, TLS, default policy).
  - Renders as a literal in the pod spec — **not for secrets**.
  - `WARDYN_DEFAULT_POLICY` is optional — the image already bakes a working default; see [Installation](#installation) for that default and the crash-loop caveat on images built before it was baked.
- `extraEnv`: raw `EnvVar` entries (so `valueFrom.secretKeyRef` works) for the secret-bearing variables [docs/ENV.md](../../../docs/ENV.md) marks 🔒: `WARDYN_OIDC_CLIENT_SECRET`, and `WARDYN_AUDIT_SINKS` (its JSON carries the SIEM `bearer_token`).
- `secretFiles.enabled` / `secretFiles.mountPath`: deliver the chart-wired DSN, admin token and age key as files instead of env.
  - Off by default.
  - See [Boot secrets as files](#boot-secrets-as-files-vault-agent--csi).
- `extraVolumes` / `extraVolumeMounts`: pod volumes and wardynd mounts, rendered verbatim.
  - Use them for a Secrets Store CSI volume or your own Secret volume behind a `WARDYN_*_FILE` path.
- `extraObjects`: extra Kubernetes objects rendered with the release, each through `tpl` (the only value that is).
  - Empty by default; see [SSH on a 443-only estate](#ssh-on-a-443-only-estate) for an Istio example.
- `persistence.enabled`: decides the recording store — `WARDYN_RECORDING_STORE=fs` with `WARDYN_RECORDING_DIR=<mountPath>/recordings` when on, `WARDYN_RECORDING_STORE=off` (no recording, no replay) when off.
  - **The chart default records nothing** until you set `env.WARDYN_RECORDING_STORE=pg` or turn on `persistence`; `wardyn setup status` shows it in the "Session recording" row.
  - With the store off, the console's Recordings screen shows "Session recording is disabled on this deployment".
  - wardynd's own default directory writes to the read-only root FS and would crash-loop the pod (it did, on 0.7.0's empty-dir spelling).
  - The chart pins the store itself — not because `pg` is unsafe here (its casts are already readable from any replica), but because one replica, the default, needs no shared store (see [High availability](../../../docs/OPERATIONS.md#high-availability)),
    - so there is no HA reason to force the unbounded-by-default `pg` store on every install.
    - `ha.enabled` takes `pg` or `off`; `pg` is needed to record.
  - Without the pin, wardynd's own process default (`pg`) would win instead, ignoring `WARDYN_RECORDING_DIR` and persisting every PTY asciicast into the control-plane database with `WARDYN_RECORDING_RETENTION_DAYS` defaulting to keep-forever.
  - An operator who wants that anyway can opt in with one key: `env.WARDYN_RECORDING_STORE=pg` (leave `persistence` off — the `pg` store needs no PVC).
  - The `<fullname>-data` claim has `helm.sh/resource-policy: keep`: turning `persistence` off (as HA requires) or `helm uninstall` keeps it and its recordings.
    - Delete it deliberately: `kubectl delete pvc <fullname>-data`.
    - A claim made before 0.9.4 lacks the annotation: run `kubectl annotate pvc <fullname>-data helm.sh/resource-policy=keep` before turning `persistence` off.
- `networkPolicy.*`: default-deny policy knobs (Postgres port, ingress sources, extra egress)
- `k8s.*`: the Kubernetes runner substrate, off by default — see [Kubernetes runner substrate](#kubernetes-runner-substrate-k8senabled) above.
- `drives.enabled`: adds `persistentvolumeclaims: get, create` to the k8s-runner Role so runs can mount per-person storage, off by default — see [User drives](#user-drives-drivesenabled) above.
- `drives.reclaim.enabled`: adds `delete` on that same rule, also off by default,
  - and **it is the one value in this chart that can destroy a member's stored bytes** — it exists only so the operator's explicit `POST /api/v1/drives/{id}/reclaim` can work.
  - Same section above.
  - Those two are the whole block: a drive's storage class is a per-drive field in the console, not a chart value.
- `ssh.*`: SSH access into a running sandbox, off by default — see [Split SSH exposure](#split-ssh-exposure) above.
  - `ssh.proxyCommand` publishes a ProxyCommand for a 443-only estate — see [SSH on a 443-only estate](#ssh-on-a-443-only-estate).
- `replicas`: **leave at 1 unless `ha.enabled=true`.**
  - A render with `replicas > 1` and no `ha.enabled` fails with an explicit message.
  - wardynd also takes a Postgres advisory lock at boot ([`cmd/wardynd/single_instance.go`](../../../cmd/wardynd/single_instance.go)) and refuses to serve if it can't get it, so a replica added by `kubectl scale` without HA mode exits instead of serving.
- `ha.enabled`: **high availability.**
  - Lets the Deployment run two or more replicas. It does not raise `replicas`, which keeps its value (1 by default): set it to 2 or more.
  - A node failure stops the control plane only when every ready replica was on that node, and the anti-affinity below prefers separate nodes without requiring them.
  - Sets `WARDYN_HA=true`, lifts the `replicas > 1` refusal, adds a PodDisruptionBudget (`minAvailable: 1`) and a preferred pod anti-affinity across nodes (an `affinity.podAntiAffinity` of your own replaces it), and keeps the audit spool on the per-pod `/tmp` emptyDir.
  - The PodDisruptionBudget renders only at two or more replicas, since one pod would block every node drain.
  - Default `false`.
  - It replaces `allowMultiReplica`, a documented clean break: a values file that still sets `allowMultiReplica=true` is refused with a pointer here, and wardynd refuses the `-allow-multi-instance` flag with a pointer to `WARDYN_HA`.
  - The chart refuses to render HA unless `WARDYN_RECORDING_STORE` is `pg` or `off` (read from both `env` and `extraEnv`;
    - the chart's own default is `fs` with `persistence.enabled` and `off` without, so set `env.WARDYN_RECORDING_STORE=pg` to record), unless `persistence.enabled` is `false`, and unless any `WARDYN_AUDIT_SPOOL` you set is under `/tmp`.
  - It also refuses a hand-set `WARDYN_HA` in `env` or `extraEnv`.
  - wardynd itself refuses `WARDYN_HA` unless the runner is Kubernetes (`k8s.enabled`) and the store is `pg` or `off`, which is the half that still holds after a `kubectl scale`.
  - The strategy stays `Recreate`: this is node-failure tolerance, not zero-downtime upgrades.
  - Per-replica limits (connection caps, rate limiters, the `via_org` byte total of a local run) add up across replicas.
  - See [docs/OPERATIONS.md#high-availability](../../../docs/OPERATIONS.md#high-availability).

### Security and capacity settings

| Value | Default | Effect |
|---|---|---|
| `auth.ssoOnly` | `false` | Makes SSO the only way into the console (`WARDYN_SSO_ONLY`). The chart refuses to render it beside `auth.adminToken`, `WARDYN_LOCAL_MODE` or `WARDYN_USER_DESKTOP`, and without `WARDYN_OIDC_ISSUER` |
| `secretStore.backend` | `pg` | Where credentials are sealed: Postgres under the age key (`pg`), or Vault (`vaultkv`) or Azure Key Vault (`azurekv`). `secretStore.vault.*` or `secretStore.azure.*` holds the connection. See [Secrets and keys](../../../docs/operations/secrets-and-keys.md) |
| `kek.provider` | `local` | The key service that wraps data keys: `local`, `transit`, `azurekv` or `awskms`. `kek.required` refuses writes without one, `kek.principalKeys` seals each person's credentials under their own key, and `kek.transit.*`, `kek.azurekv.*` and `kek.awskms.*` configure the service |
| `kek.azurekv.keyPrevious`, `kek.azurekv.signingKeyPrevious`, `secretStore.azure.clientIdPrevious` | unset | Off by default. The key pair `kek.azurekv.key` replaced, read-only, for an RSA to oct-HSM move (not live-qualified by the project; the operator qualifies it). See [the move](../../../docs/operations/azure-oct-hsm-kek.md) |
| `maxConcurrentRuns` | `0` | Caps non-terminal runs across the deployment (`WARDYN_MAX_CONCURRENT_RUNS`); `0` is unlimited. A create past it is `422` |
| `trustedProxies` | `""` | CIDR list of reverse proxies whose `X-Forwarded-For` names the client (`WARDYN_TRUSTED_PROXIES`); empty trusts none |
| `goMemLimit` | `"400MiB"` | Go soft memory limit (`GOMEMLIMIT`); keep it near 80% of `resources.limits.memory` |

Where this chart is headed: [ROADMAP.md](../../../ROADMAP.md).
