> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Organisation runners in a Kubernetes cluster

- An organisation runner is a `wardyn-runnerd` pod that places each run as an agent pod and a proxy pod in a dedicated runs namespace of the cluster it runs in.
- It dials the organisation outbound only: the control plane never reaches into the cluster.
- This page is for the platform engineer who installs it and the security operators who claim and run it. Design and residuals: [the design note](../design/0.9/k8s-runnerd.md).

## When to use it

| Situation | Use |
|---|---|
| Compute lives in a cluster the control plane should not dial into (another cloud, another account, on premises) | An organisation runner: this page |
| The control plane runs in the cluster that also runs the sandboxes | The control-plane chart's `k8s.enabled` substrate: [Kubernetes runner substrate](../../deploy/helm/wardyn/README.md#kubernetes-runner-substrate-k8senabled) |
| A person's own machine | A client-mode runner: [Managed laptops](hybrid-laptops.md) |
| A run must reach a service inside the cluster (an artifact registry, a model gateway) | Not an organisation runner: see [In-cluster services are unreachable](#in-cluster-services-are-unreachable) |

- An organisation runner belongs to the organisation, not to a person. Its owner column is empty and its [trust class](#trust-class) is `org_cluster`.
- It takes runs only through an organisation [runner pool](runner-pools.md); no user pool can hold it.

## Requirements

| Requirement | Detail |
|---|---|
| Kubelet version | 1.31 or newer on every schedulable node of the sandbox architecture. Boot refuses with `kubelet_below_floor` and names the nodes. |
| NetworkPolicy enforcement | The CNI must enforce policy. Boot runs an egress canary and starts only on an `enforced` verdict. |
| Runs namespace | Exists before the install, is dedicated to this runner, and is covered by no platform default-deny policy. The chart never creates it. |
| Storage | One ReadWriteOnce volume, `10Gi` unless `persistence.size` says otherwise. NFS-class and ReadWriteMany storage are unsupported because the state relies on `flock`. |
| Node list | The ServiceAccount lists every Node in the cluster (cluster-wide read of names, addresses, labels, taints and images). A cluster that refuses this cannot host organisation runners. |
| Pod-to-ClusterIP traffic | The cluster must not rewrite its source address (for example kube-proxy `masqueradeAll`). Boot refuses with `relay_source_rewritten`. |
| Organisation URL | `WARDYN_RUNNER_ORG_URL` is set on the control plane. The runner's `org` value must match it. |
| Control-plane URL port | The port of the organisation's control-plane URL equals `relay.servicePort` (`443` by default). A run whose URL port differs is refused. |
| Two people | Under four-eyes, the security operator who claims is a different human from the one who minted. |

- `GET /api/v1/runners` shows each Kubernetes runner's own NetworkPolicy verdict, `network_policy`, the worst across the runner's runs namespaces, and its check time, `network_policy_checked_at`. The runner reports both. They are absent when the runner has sent none or this replica cannot read its caps. The console does not show them yet.
- Runnerd records the Node each run's pods bound to. Do not reuse a Node name for another machine while any run's pods remain: see [Sandbox node lost](#sandbox-node-lost-or-partitioned).
- Replacement nodes take fresh names. That includes names derived from a reusable address and hostnames kept across an on-premises rebuild.

## Install

1. A security operator mints a single-use `wdr_` token with `wardyn runner org-token mint --name <name>` (`POST /api/v1/runners/org-tokens`). It lasts 72 hours and prints once. The console has no form for this.
2. Create the two namespaces. The runner's own namespace holds only runnerd; the runs namespace holds every sandbox.

   ```sh
   kubectl create namespace wardyn-runner
   kubectl create namespace wardyn-runs
   ```

3. Store the token in a Secret under the key `token`. The chart never templates it.

   ```sh
   kubectl -n wardyn-runner create secret generic wardyn-runner-registration \
     --from-file=token=/dev/stdin
   ```

4. Write `values.yaml`. The chart refuses to render without `org`, `runsNamespace`, `sandbox.arch` and `registration.existingSecret`.

   ```yaml
   fullnameOverride: wardyn-runner
   org: https://wardyn.example.com
   runsNamespace: wardyn-runs
   sandbox:
     arch: amd64
   registration:
     existingSecret: wardyn-runner-registration
   limits:
     totalCPU: 16
     totalMemory: 64
     totalDisk: 400
   apiServer:
     peers:
       - ipBlock: {cidr: 10.0.0.2/32}
   egress:
     hardDenyCIDRs: ["10.244.0.0/16", "10.96.0.0/12"]
   ```

5. Install the chart for the release you run, from the registry or from a checkout of that release.

   ```sh
   helm install wardyn-runner oci://ghcr.io/cjohnstoniv/charts/wardyn-runnerd --version <release> \
     --namespace wardyn-runner -f values.yaml
   ```

   For a checkout, use `deploy/helm/wardyn-runnerd` in place of the `oci://` reference and drop `--version`.

6. Read the fingerprint the init container printed.

   ```sh
   kubectl -n wardyn-runner logs deploy/wardyn-runner --all-containers
   ```

7. A second security operator, signed in as themselves (an API token cannot claim), finds the runner with `wardyn runner list --all` and claims it with `wardyn runner claim-org <runner-id> --fingerprint <fingerprint>` (`POST /api/v1/runners/{id}/claim-org`). An unclaimed runner expires after 24 hours. Then confirm its labels: `wardyn runner label <runner-id> --accept-proposed`.
8. An admin adds the runner to an organisation pool with `wardyn runner pool add <pool> <runner>` (`PUT /api/v1/runner-pools/{pool}/runners/{runner}`). `wardyn runner pool remove`, or `DELETE` on the same path, takes it out. An organisation runner goes only into an organisation pool. It serves each runs namespace for one pool only: see [Several runs namespaces](#several-runs-namespaces).
9. Confirm in *Admin → Runners* that the runner is Online, reports its architecture and shows the trust class "Organization cluster". Runnerd connects only after its boot checks, the network-policy canary among them, pass.
   - The chart sets no readiness probe: a `Running` pod or a finished `kubectl rollout status` can still be waiting on the canary.
10. Delete the registration Secret. The chart mounts it optional, so restarts keep working.

- The chart is published with each release from 0.11.0-rc.8, beside the control-plane chart and signed the same way ([verify it](../VERIFY.md#4-verify-the-helm-chart)). Its version is the release version without the `v`, and `image.tag` defaults to that same release, so `--version` pins both. Pin the same version on `helm upgrade`.
- Helm applies the `WardynWorkload` CRD from `crds/` once and never upgrades it. On each upgrade, apply the CRD from the release you move to by hand first: see [the WardynWorkload resource](workloads.md#kubernetes-the-wardynworkload-resource).
- The registration token already fixes `owner_kind` as organisation, so the runner is `org_cluster` from registration. The claim records who bound it and when.
- A break-glass mint (an admin API token under four-eyes) is audited `governance.change.bypass` and never counts as the second human. Claiming it is audited `runner.claim` with `break_glass` true.
- The init container runs `wardyn-runnerd register --substrate k8s --if-unregistered`. The Ed25519 key is generated on the volume and never leaves it.
- Register measures nothing on Kubernetes, so it refuses until the three totals are set: `limits.totalCPU` in CPUs, `limits.totalMemory` and `limits.totalDisk` in GB.

### Values

| Value | Meaning |
|---|---|
| `org` | The organisation's public HTTPS URL (required) |
| `runsNamespace` | The pre-existing runs namespace. Empty, or equal to the release namespace, fails the render (required) |
| `extraRunsNamespaces` | More pre-existing runs namespaces beside `runsNamespace`, which stays the default: see [Several runs namespaces](#several-runs-namespaces). Each is unique and not the release namespace, or the render fails. Fit checks read the default quota only; tighter extra quotas refuse at pod create |
| `sandbox.arch` | `amd64` or `arm64` (required): pinned as every run pod's `kubernetes.io/arch` selector |
| `sandbox.maxPodLifetime` | Upper bound on both pods' `activeDeadlineSeconds`; default `168h` |
| `labels` | `{}`; labels this runner proposes, for example cluster and region; a security operator confirms them |
| `image.repository`, `image.tag`; `proxyImage.repository` | Runnerd and proxy images. An empty `image.tag` means the chart's app version, which the proxy image also takes |
| `persistence.size`, `persistence.storageClass` | The runner's volume: `10Gi` and the cluster's default storage class unless set |
| `registration.existingSecret` | The Secret holding the token under `token` (required) |
| `limits.*` | `maxRuns`, `totalCPU`, `totalMemory`, `totalDisk`, `perRunCPU`, `perRunMemory`, `perRunDisk`; zero leaves a flag out |
| `recording` | `pg`, `fs` or `off`: the runner's ceiling for session recording |
| `trustedCA.configMap` | A ConfigMap holding a PEM bundle under `ca.pem`, trusted by the org session, the proxy and the sandbox |
| `relay.servicePort`, `relay.targetPort` | The Service port (`443`) and the pod port (`8443`) |
| `sink.port` | The decision sink port on the same Service (`8444`) |
| `clusterDomain` | The cluster DNS suffix (`cluster.local`) |
| `apiServer.ports`, `apiServer.peers` | The apiserver egress rule: ports `443` and `6443`, and raw NetworkPolicy peers |
| `egress.orgCIDRs`, `egress.extra`, `egress.hardDenyCIDRs` | The organisation egress rule, extra raw egress rules, and extra CIDRs every proxy denies. With no denied CIDR and no `apiServer.peers`, the runner logs a warning at start |
| `k8s.*` | Sandbox placement: `sandbox.nodeSelector`, `tolerations`, `affinity`, `priorityClassName`, labels, `runtimeClasses.CC2` and `CC3`, `imagePullSecret` |
| `k8s.linuxVM` | `true` offers Linux VM sandboxes as pods under `runtimeClasses.CC3`, which must name a microVM runtime such as Kata: see [Linux VM sandboxes](linux-vm-sandboxes.md#on-a-kubernetes-runner) |
| `drives.enabled` | `true` lets runs mount a drive an administrator keeps on this runner: see [Drives kept on this runner](#drives-kept-on-this-runner) |
| `rbac.create` | `false` when a platform team applies the RBAC itself: see [RBAC order](#rbac-order) |
| `workloads.namespaces` | Namespaces whose `WardynWorkload` resources runnerd watches (`WARDYN_RUNNERD_WORKLOAD_NAMESPACES`). Each gets a Role for `wardynworkloads` and `wardynworkloads/status`, which is patch-only. The CRD is applied by hand on an upgrade: see [the WardynWorkload resource](workloads.md#kubernetes-the-wardynworkload-resource) |

- `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` and `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY` have no values. The chart refuses `k8s.allowUnenforcedNetPol` and `k8s.ackAmbientDefaultDeny`, and runnerd refuses to boot with either variable set.
- The chart passes flags and `WARDYN_RUNNERD_*` settings to runnerd; every one is listed in [ENV.md](../ENV.md).

## Trust class

| Class | Meaning |
|---|---|
| `personal` | A person's own runner (the default for every existing runner) |
| `managed_device` | An administrator's assertion that the device is managed |
| `org_cluster` | An organisation runner. This class holds if and only if the runner is organisation-owned |

- Only a security operator changes a class: `wardyn runner trust <runner-id> <class> --reason <text>` (`PUT /api/v1/runners/{id}/trust`), or the trust section of *Admin → Runners*. It goes through the governance-change path and is audited `runner.trust.write`.
- An organisation runner is always `org_cluster` and cannot be changed. The write moves a person's runner between `personal` and `managed_device` only.
- A runner cannot raise its own class: the registration payload, capabilities and posture never feed the column.
- Trusting `org_cluster` means trusting that cluster's administrators with the per-run and keystore Secrets, etcd backups and the per-run MITM key, and to launch as any service identity bound to the runner's pools ([Workloads](workloads.md#bind-a-namespace)).
- The delivery policy can differ per class (`by_trust`, falling back to the global row). A run is judged at the highest class among its eligible runners and bound to a runner of that class.
- A downgrade does not pull values already delivered. A resident delivery or revive that finds the class changed is refused `runner_trust_changed`.
- The CC3 floor is unchanged: no runner takes a resident credential for a CC3 run.

## What the chart applies

| Object | Rule |
|---|---|
| Deployment | One replica, `Recreate`. Never raise the replicas: `serve.lock` keeps one writer |
| RBAC, each runs namespace | The control-plane chart's sandbox Role plus `pods: patch` (for the stop-proof finalizer). `watch` on pods only, for the pod waits. No `services` or `endpointslices`: runner mode makes no per-run Service. |
| RBAC, each workload namespace | `wardynworkloads` `get`, `list` and `watch`, and `wardynworkloads/status` `patch`. No Secret, nothing cluster-wide |
| RBAC, runner namespace | `secrets: create, get, delete, deletecollection` |
| RBAC, cluster | `runtimeclasses: get` and `nodes: list` only |
| Agent pod policy | Egress only to its proxy |
| Proxy pod policy | Egress as before, plus runnerd on the relay and sink ports |
| runnerd ingress | Only from proxy pods of the runs namespaces, on the relay and sink ports |
| runnerd egress | DNS, the apiserver, and the organisation: port `relay.servicePort` to `egress.orgCIDRs` |
| Runs namespace | No default-deny policy: it would trip the canary |

- Sandbox pods have no ServiceAccount token mounted, and a pod can name only a ServiceAccount of its own namespace.
- With `apiServer.peers` empty, runnerd may reach TCP 443 and 6443 at any address, including the pod network. Set `ipBlock` peers for the control plane.
- With `egress.orgCIDRs` empty, port `relay.servicePort` is open to `0.0.0.0/0` except RFC 1918, `100.64.0.0/10`, `169.254.0.0/16` and Azure's WireServer `168.63.129.16/32`.
- `pods: patch` can also change a running pod's image. It adds no authority beyond the pod create, exec and NetworkPolicy create the runner already holds in that namespace.

### RBAC order

1. Helm applies RBAC kinds before the Deployment on install and upgrade, so a default install needs nothing.
2. With `rbac.create=false`, apply the ClusterRole, ClusterRoleBinding and every Role and RoleBinding before the image starts, and again before any upgrade that adds a verb. The Roles are one per runs namespace, one in runnerd's own namespace and one per `workloads.namespaces` entry.
3. Render what the chart would apply: `helm template wardyn-runner deploy/helm/wardyn-runnerd -n wardyn-runner -f values.yaml --set rbac.create=true --show-only templates/rbac.yaml`.
4. Runnerd's boot access review refuses to start while any verb is missing, and names the missing verbs. `pods: watch` is not asked: without it the pod waits poll.

## Mixed architectures

- One release serves one architecture: `sandbox.arch` is `amd64` or `arm64`.
- A mixed cluster installs two releases. Each takes its own release name, registration Secret (a fresh token) and runs namespace.
- A runs namespace cannot be shared: the foreign-object check refuses one holding another runner's objects.
- A `kubernetes.io/arch` in `k8s.sandbox.nodeSelector` of another architecture refuses boot. A node affinity that excludes the architecture is not checked: the pods stay `Pending` instead.

## An isolated pool for barrier runs

- Taint and label the pool's nodes, for example `isolated=true:NoSchedule` and `pool=isolated`. Put the matching toleration and node selector in the RuntimeClass's `scheduling`, and pin it with `k8s.runtimeClasses.CC3` (or `CC2`). Kubernetes adds both to pods of that class (agent and warm pool pods) only.
- The taint is what keeps other pods off the pool. Wardyn cannot add it, so setup status warns when a pool node has none. Leave the pool's toleration and selector out of `k8s.sandbox.*`: the proxy, the canary and CC1 runs use that placement.
- Runnerd refuses to boot when a pinned CC2 or CC3 RuntimeClass tolerates a taint but has no `scheduling.nodeSelector`, or cannot be read. It also refuses when `k8s.sandbox.tolerations` tolerates a taint the class tolerates, or a selector key disagrees. A class with no `scheduling` boots with a setup warning.
- Each run of CC2 or CC3 reads its class again and holds it to the same rule, so a class made or changed after boot is checked too. A run whose class breaks the rule, or cannot be read, is refused before anything is created, and the runner stops offering a class that breaks it.
- A class meant for every node needs no `scheduling`, or a selector every node carries, such as `kubernetes.io/os: linux`. Wardyn reads the RuntimeClasses when the runner starts: restart it after you create or change one.
- `sandbox.arch` adds `kubernetes.io/arch` to every pod. A RuntimeClass that selects another architecture is refused at boot. Runner affinity and a run's own architecture are not judged at boot; a pod they exclude fails at the start-time limit.
- The fit warning and the start-time limit judge the agent pod with the RuntimeClass's selector, tolerations and overhead. A CC3 pod that no pool node can take fails at the start limit. It is never placed elsewhere. A queued run is judged on the general nodes when it is promoted.
- The NetworkPolicy canary also runs under the CC3 RuntimeClass on the pool's nodes. If it does not prove enforcement there, CC3 is withdrawn and the other classes keep starting ([each pinned class](kubernetes-known-gaps.md#each-pinned-class)).

## Several runs namespaces

- One runner can place runs in several runs namespaces, so a pool for each team keeps its runs in the team's own namespace. The first namespace, `runsNamespace`, is the runner's default.
- One runnerd reaches every namespace it lists. A team that needs hard separation from another keeps its own runner and runs namespace.

1. Create each extra namespace as you created the first, dedicated to this runner.
2. List it under `extraRunsNamespaces` and run `helm upgrade`. The chart gives each namespace the same Role, RoleBinding and ingress rule, and passes one `--runs-namespace` flag for each.
3. Add the runner to each team's pool with that team's namespace: `wardyn runner pool add <pool> <runner> --runs-namespace team-a`. Leave the flag out for the runner's default namespace.

| Rule | Result |
|---|---|
| The namespace is fixed when the runner joins the pool. To change it, remove the runner and add it again | A different namespace for a runner already in the pool is refused `runner_pool_member_mismatch` (`422`) |
| A runner serves each named namespace for one pool | "This runner already serves {namespace} for another pool." |
| A membership with no namespace uses the default and excludes every other pool | "This organization runner is already in another pool. Remove it from that pool first." |
| A name that is not a namespace name: lowercase letters, digits and `-`, at most 63 characters | `400` |
| A runner that does not advertise the namespace is not eligible for it | The run is refused `runner_pool_no_eligible_member` |
| A namespace the runner no longer lists | The create is refused at dispatch, and runnerd refuses it as `runs_namespace_not_served` |

- Boot runs the access review, the foreign-object check and the egress canary for every listed namespace. A namespace holding another runner's objects, or one where the canary is not `enforced`, refuses boot.
- Boot is also refused while a live run is recorded in a namespace the runner no longer lists, since runnerd could not stop its pods. List the namespace again until those runs end.
- The pool's use policy decides who may use each namespace. With second-human governance on, removing the runner from a pool that carries a use policy is held for a super admin: see [Governance writes](governance-writes.md).
- `runner_pool.runner.attach` and the run's placement record carry `runs_namespace`.

## Drives kept on this runner

- An administrator can keep a drive on this runner: a claim you create (`k8s_pvc_static`) in one of its runs namespaces. Runs that attach the drive then go to this runner, in that namespace, and nowhere else. runnerd never creates, lists or deletes a claim.
- It is off by default in two places: `features.org_runner_drives.enabled` in the site config, and `drives.enabled` in this chart.

1. Create the claim in the runs namespace under the name Wardyn derives. `POST /api/v1/drives/preview` prints a person's or a team folder's name, and a portal allocation's response gives its `object_name`. Use `ReadOnlyMany` or `ReadWriteMany` for several nodes. On a control plane not on Kubernetes, keep the drive first (step 4); the preview answers 422 until it has a place.
2. Set `drives.enabled=true` and run `helm upgrade`. Each runs-namespace Role gains `persistentvolumeclaims: get`, and runnerd's boot access review requires it.
3. Add the runner to the pool with the namespace named, even when it is the runner's default: `wardyn runner pool add <pool> <runner> --runs-namespace <namespace>`. A membership that leaves the namespace out cannot hold a place.
4. Keep the drive there (super admin). There is no CLI command for it yet:
   - `PUT /api/v1/drives/{id}/place` with `{"runner_id": "<runner id>", "runs_namespace": "<namespace>"}` answers `200` with the place: `{"drive_id": "…", "runner_id": "…", "runs_namespace": "…", "placed_at": "…"}`.
   - Every place write also needs `"old_servers_stopped": true`: your statement that every control-plane replica runs this release (below).
   - `DELETE /api/v1/drives/{id}/place` removes it and answers `204`.
   - `GET /api/v1/drives/places` answers `{"places": [ … ]}`, one place as above for each kept drive.
   - `wardyn drive get` does not include places. Save `GET /api/v1/drives/places` beside it. After `wardyn drive set` into a new database, send the `PUT` above for each kept drive with the runner's id there, once every old server is stopped. Until then the drive has no place, and on a control plane not on Kubernetes a run with it is refused.

| Rule | Result |
|---|---|
| Only an organisation `k8s_pvc_static` drive with no second place, on a claimed organisation cluster runner | Otherwise `422 drive_place_refused` |
| A runner that reports it does not mount drives in that namespace | `422 drive_place_refused`. An offline runner is checked when a run starts |
| A run with the drive goes to this runner, in that namespace | A pool without it, a membership in another namespace, or a run that also attaches a drive kept elsewhere is refused `drive_not_in_pool` |
| The site config switch is off | `PUT` answers `403 org_runner_drives_off`. Stored places still hold: a new run with a kept drive is refused `drive_not_in_pool`, and the drive mounts nowhere new until the switch is on again or its place is removed. `DELETE` and `GET` still work |
| The runner is revoked, or stops listing the namespace | The place stays, and runs with the drive are refused. Move it with `PUT`, or remove it |
| A backend change or a second place on a kept drive | `422 drive_place_refused`, also when the edit races a `PUT`. Remove the place first |
| Deleting the drive | Removes its place, under `drive.delete` |

- Allocations, the read-only rule and portal folders are unchanged: the place decides where a drive mounts, not who mounts it. A place has no read-only setting and no claim name of its own: the allocation sets the mode, and Wardyn derives the name.
- A place names a claim, not data. Moving it with `PUT` points every allocation of the drive at the claim in the new place, with whatever that claim already holds; nothing is copied.
- Deleting or moving a place, or turning the switch off, does not stop a dispatch retry of a run admitted before: it keeps its mount, on its runner. Stop the run to end it. A place gives no revive.
- Place writes are a super admin's, recorded by `drive.place.write` and `drive.place.delete`. They are not held for a second person. `run.drive.mount` records each mount with the claim as `object`.
- Every place write is refused `409 drive_place_sample_warming` until the server that answers has watched the database's sessions for two minutes. An older `wardynd` reads no place, and would mount a kept drive as if it had none.
- The chart's `Recreate` strategy stops every older replica before a new one starts; with any other rollout, stop them first. A write is refused `409 drive_place_old_server`, which nothing overrides, while the server has seen in that time a `wardynd` before this release or one whose label cannot be read.
- A write is refused `409 drive_place_unknown_sessions` while the server has seen a session on its own database login that names no release, such as a `psql` session. Check each one, then resend with `"confirm_sessions_digest"` set to the answer's `sessions_digest`, which the audit row records.
- If you resend a digest and the sessions have changed, the answer is `409 drive_place_sessions_changed` with a new digest while some are still unknown; check the new set. If none is left, the write goes through. A server that has newly seen an older `wardynd` answers `drive_place_old_server` instead.
- While any drive has a place, each server records `drive.place.old_client_seen` once each UTC day for each distinct application label it sees.
- The fence guards place writes, not runs. An older `wardynd` that serves while a drive has a place still takes runs, and can mount that drive as if it had none.
- Never boot one while any drive has a place, `WARDYN_ALLOW_UNKNOWN_MIGRATIONS` included; remove every place first.
- If `drive.place.old_client_seen` names a server, stop that process at once and check that it has ended: it can still dispatch queued and scheduled runs with no request arriving. Then stop or review the runs it started. Taking it out of its Service cuts its traffic while you stop it, and never replaces stopping it.
- A drive whose `object_scheme` is `slug` (rows older than per-id claim names) names its claim from its name. Renaming it, which needs `?confirm=rehome` while it is allocated, points its place at the claim of the new name, so create that claim first. A drive whose scheme is `id` names its claim from its id, and a rename never changes it.
- Wardyn decides which runs ask for a claim. It does not separate pods that share a namespace. A pod can mount only a claim in its own namespace, so each cluster's runs namespace is the boundary.
- Inside that namespace, a pod that any runner serving the namespace creates can mount any claim there, with or without `drives.enabled`: Kubernetes checks no permission on a claim a pod names (R18).
- Give teams that must not read each other's drives their own runs namespace in each cluster, and keep only drive claims in a runs namespace. Never register two runners that serve such teams on one namespace of one cluster.
- runnerd checks only a claim name's drive or portal prefix. Wardyn names drive claims `wardyn-drive-<drive-id-hex>-<home>` or `wardyn-drive-<drive-slug>-<home>`, and portal claims `wardyn-portal-…`.
- Linux VM sandboxes refuse drives. PVC drives under Kata are untested: a cluster that advertises a Kata runtime class is not a tested combination.

## Sizing

A run reserves an agent pod and a proxy pod. Which settings size them depends on where the runner runs:

| Where the runner runs | Agent size | Proxy size | Request ratio |
|---|---|---|---|
| This page: an installed `wardyn-runnerd` | The run's applied limits, which the control plane sends as explicit limits | `500m` and `256Mi` (`400Mi` for a run with an Azure route) | None: requests equal limits |
| The control-plane chart's own substrate (`k8s.enabled`) | As above | `WARDYN_PROXY_CPU_MILLIS` and `WARDYN_PROXY_MEMORY_MIB` | `WARDYN_SANDBOX_REQUEST_RATIO` |

- The control plane sends the run's applied CPU and memory, including a pool's default and any cap that applies ([`resources_applied`](runner-pools.md)). With no pool default or tighter cap, a run without limits of its own gets `WARDYN_SANDBOX_DEFAULT_CPU_MILLIS` and `WARDYN_SANDBOX_DEFAULT_MEMORY_MIB`, else the compiled-in `2000m` and `4096Mi`; the chart sets `1000m` and `2048Mi`.
- The proxy size and the ratio are the daemon's own, process-local. They never reach an installed `wardyn-runnerd`, which has no ratio or size setting of its own.
- With no ratio, an agent pod requests its whole limit. That keeps its pod in the Guaranteed class; it does not make a pod immune to node-pressure eviction or to the kernel's out-of-memory kill.
- A run with the compiled-in `2000m` and `4096Mi` agent reserves `2500m` and 4352Mi of requests with no ratio. The control-plane chart's `1000m` and `2048Mi` agent reserves `1500m` and 2304Mi.

Runs that fit a node by CPU requests alone, before the node's own reservations and other pods. Each column states its agent size:

| Node | Installed runnerd, `2000m` agent | Control plane, `2000m` agent, ratio unset / `0.5` | Control plane, chart `1000m` agent, ratio unset / `0.5` |
|---|---|---|---|
| 4 vCPU | 1 | 1 / 2 | 2 / 4 |
| 8 vCPU | 3 | 3 / 5 | 5 / 8 |
| 16 vCPU | 6 | 6 / 10 | 10 / 16 |

- The ratio scales the agent's requests only. The proxy pod stays at its full `500m`, so `0.5` gives `1500m` per run at a `2000m` agent and `1000m` at a `1000m` agent.
- Memory is a second bound. Its per-run requests are the sums above.
- The cost is overcommit. Pods that run at their limits use more than the scheduler counted, so CPU is throttled and memory pressure evicts or OOM-kills them. Start near `1` and lower it only while real usage sits well below limits: [`WARDYN_SANDBOX_REQUEST_RATIO`](../ENV.md#wardyn_sandbox_request_ratio).

## Upgrade

1. Read the release notes for a verb added to the Roles. Apply that RBAC first when `rbac.create` is `false`.
2. Run `helm upgrade` with `--version <release>`, or from a checkout with the new `image.tag`. The chart pins runnerd and the proxy to one tag.
3. `Recreate` stops the old pod before the new one starts. The organisation supports runnerd N and N-1.
4. Runs survive the restart only if runnerd is READY again and each proxy renews before its deadline: see [Self-lapse](#self-lapse-and-outages).
5. Confirm in *Admin → Runners* that the runner is Online again, with its architecture and trust class, as in install step 9. A `Running` pod does not show that the canary passed.

To drain a runner before maintenance:

1. Upgrade the control plane first. A control plane older than this release does not read drains.
2. Drain the runner: `wardyn runner drain <runner> --reason <text>`. It prints how many runs are in use on it.
3. Wait for 0 in use, or upgrade within the proxy deadline. The drain waits for any launch placing a run there, so once it returns, In use counts every run that will start on the runner. A run survives only if runnerd is READY again before its proxy's last renew plus 60 minutes (see [Self-lapse](#self-lapse-and-outages)).
4. Upgrade or restart runnerd, check Online, then `wardyn runner undrain <runner>`. A run lost meanwhile is contained and stays lost with reason `outage`; there is no revive on Kubernetes.

- The state volume holds the runner's identity. If it is lost, mint a new token, use a fresh volume and revoke the old runner. There is no re-key.
- Upgrade the control plane first. Runnerd N-1 keeps working against it.

## Self-lapse and outages

| Fact | Value |
|---|---|
| Proxy deadline | The send time of its last successful renew plus 60 minutes |
| Renew cadence | Every 10 minutes (plus or minus 1) after a success; every 30 seconds (plus or minus 5) after a failure |
| At the deadline | The proxy closes tunnels, drains its sink, exits non-zero and is never restarted |
| Decisions during an outage | Buffered up to the grant: 5,000 records or the byte credit, whichever comes first |
| Pod lifetime | Both pods end at `sandbox.maxPodLifetime` (default `168h`) at the latest |

- A run survives a runnerd outage only if runnerd is READY again, so that the relay forwards, and the proxy's next renew succeeds before its deadline. Boot counts against the budget.
- Until the organisation leases the run again, a restarted runnerd also stops the proxy on its own. The stop comes at the run's end time or token lapse, whichever is sooner, but no sooner than 10 minutes and no later than one hour after the restart.
- With healthy renewals the last success is at most about 11 minutes before the crash, so a runner READY again within about 48 minutes keeps its runs. That is an example, not a guarantee.
- Renewals that were already failing shorten the budget: last success at minute 0, runnerd down from minute 40 to 61, and the run lapses at minute 60.
- After the deadline the agent stays up without network until runnerd returns, then is contained and the run is lost with reason `outage`. There is no revive on Kubernetes.
- During an outage new requests are refused once the grant is used. Approvals and brokered internal routes fail while the relay is down; the run itself is not ended.
- The deadline runs on the boot clock, which counts suspended time, so a paused node does not extend it.
- Identity renewals are audited as `identity.renew`: on a Kubernetes runner a run writes 6 rows an hour, not 2.

## Failure modes

| Event | What happens | What you do |
|---|---|---|
| Runner offline, inside the budget | Pods keep running; decisions buffer; the run continues on reconnect | Restore runnerd |
| Runner offline past a proxy's deadline | That proxy exits; the run is lost `outage` | Restore runnerd; the run does not revive |
| Proxy cannot renew its run token at start | It exits about a minute after it starts; the run fails with "the run's proxy could not renew its run token with the organisation:" and its last renew error | Let the cluster reach the host and port the error names |
| Proxy crashes, runs out of memory or lapses | Terminal: the pod stays `Failed`, runnerd contains the run and settles its decisions | Start a new run |
| Relay lost | First-use approvals are denied; decisions buffer | Restore the relay Service |
| New proxy pod's IP still fenced for an earlier run | The runner stops that pod, proves it stopped and starts another, preferring another node, up to twice. The run fails with `relay_ip_fenced` only if every try is given a held address or a pod can't be proven stopped | Start the run again. The address frees when the earlier run's stop is confirmed: see [Sandbox node lost or partitioned](#sandbox-node-lost-or-partitioned) |
| Revoked while online | The org ends the runner's runs `runner_revoked`; runnerd stops every proxy, tears down every sandbox and deletes the per-run and keystore Secrets | Reinstall with a fresh token if wanted |
| An extra container never starts: an image it cannot pull, a platform it lacks, or an image that needs root | The run's start fails with the container's name and its waiting reason | Fix the image or its platform, then start a new run |
| Something other than Wardyn removes a held run's scheduling gate | Wardyn's release, or the recovery for a lost dispatcher, finds the gate gone. The run fails and its sandbox is stopped. Its containers may have started before the readback | Start a new run; check that nothing else edits the run pod's scheduling gate |
| The answer to Wardyn's own release is lost or comes too late | The run does not go on: it is failed from `STARTING` and its sandbox stopped. Its containers may have started, after the readback, before the stop. A release the cluster refuses outright releases nothing | Start a new run |
| A store or runner call fails while a held run is being ended | The next stop or the sandbox sweep retries it, and the network policies stay until the pod is gone. A run whose failed write errors twice stays `STARTING` until the sweep ends it, once the 90 second lease is stale | Start a new run. A run on a person's own runner whose pod is gone is the exception in the next row |
| A held run's dispatcher is lost during the hold | Once the lease is stale, the run is failed from `STARTING` and its sandbox torn down. On a person's own runner, a run whose pod is already gone is the exception: it runs nothing and stays `STARTING` until killed | Start a new run; kill an own-runner run that stays `STARTING` |
| runnerd restarted while a run was held | The run fails, since the hold's record is in runnerd's memory | Start a new run |
| Revoked while offline and never returning | Nothing releases the stop-proof finalizer or the policies | Follow [Revoked and gone](#revoked-and-gone) |
| A stop an earlier release held | Its proxy pod stays `Failed` and deleting with the proxy never started; its policies and its Secret, with the run's secret values and managed files, stay | Upgrade the runner: it retries the stop when it reconnects. A run still held after that keeps its fence: see [A stop still held after the upgrade](#a-stop-still-held-after-the-upgrade) |
| runnerd's node lost | The old pod stays Terminating and the volume stays attached | Force-delete the pod, or taint the node `node.kubernetes.io/out-of-service`; proxy deadlines bound egress meanwhile |
| Boot refusal | runnerd exits with a named error | See the table below |

| Boot error | Cause | Remedy |
|---|---|---|
| Canary not `enforced` | The CNI does not enforce policy, or a platform default-deny covers the runs namespace | Use a CNI that enforces; use a runs namespace the deny does not cover. No override exists |
| Access review names verbs | A Role or ClusterRole verb is missing | Apply the RBAC ([order](#rbac-order)) |
| Foreign objects | The runs namespace holds `wardyn.managed` objects with another `runner-id` or none | Clean the namespace, or use another |
| Relay Service not one IP | The Service does not resolve to exactly one ClusterIP | Fix the Service; do not use a headless one |
| `relay_source_rewritten` | The cluster rewrites pod-to-ClusterIP source addresses | Unsupported: use a cluster that keeps pod source addresses |
| `kubelet_below_floor` | A schedulable node of the sandbox architecture runs a kubelet older than 1.31 | Upgrade the named nodes |
| No decision sink | The decision sink did not start, so the runner refuses to create a sandbox | Read the sink error in the log |
| Arch conflict | `k8s.sandbox.nodeSelector` names another `kubernetes.io/arch` | Remove the key or match `sandbox.arch` |

- The kubelet floor is conservative. Since [Kubernetes 1.27](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/) the kubelet moves a deleted pod to a terminal phase first, except static pods and force-deleted pods without a finalizer. [Pod disruption conditions](https://kubernetes.io/docs/concepts/workloads/pods/disruptions/#pod-disruption-conditions), including `DeletionByPodGC`, are stable since 1.31.
- Below the floor a stop has no terminal status, so the run waits in termination unknown instead of ending.
- A node that joins below the floor after boot is shown on the runner card.

## Sandbox node lost or partitioned

A run on a lost node is fenced at the relay before its first delete. Both pods stay Terminating; runnerd keeps the NetworkPolicies, the per-run Secrets and the liability, and reports the run to the organisation as `ContainmentPending`. Other runs on the runner stay READY.

| Node state | Do |
|---|---|
| Powered off, confirmed out of band (provider console or management controller) | Taint it `node.kubernetes.io/out-of-service`. This releases a run whose Node object still shows the machine recorded when the run bound. If the Node object is already gone, record "Node powered off" (last bullets) |
| Partitioned, or state unknown | Nothing destructive: no taint, no force delete. The run waits until the node returns or is confirmed off |
| Healthy node, no causal association, no status bound | Two security operators record "No prior holder", while the holder still reports the pod's terminal status. If another machine held the name, the record is "Node powered off" |
| Node name reused | Only the two-person "Node powered off" record, covering every machine that used the name since the run bound |

- The taint is read only for a run whose Node has a causal association, still shows the machine recorded at binding, and has no recorded name reuse. It is never a release for a reused name.
- A deleted Node object is not confirmation. The record binds to the run, its pods, the node name and the machine.
- A force delete is never evidence. Runnerd's finalizer keeps the object, and runnerd keeps the fence. Never strip `wardyn.dev/stop-proof` by hand.
- Where another machine held the name, drain and power off the replacement, and delete its Node object, before recording the original machine's release.
- An anchored container whose closing list differs only in InternalIP is refused tier 1 and takes the record path. That is the safe side of a rebooted node that returns on a new address.
- The pending run keeps its concurrency slot, and a reinstall refuses until the namespace is clean.
- Make the record on the run's detail page (*Record the node's state*, shown to security operators while the run is held), or with `wardyn runner node-record <run-id> --attestation node_powered_off|no_prior_holder --source provider_console|management_controller|other --source-id <id>` (`POST /api/v1/runs/{id}/node-record`). Both show the machines the runner recorded and send them with the record.
- The admin token and personal API tokens cannot make a node record, so the CLI works only in local mode; on an SSO deployment, propose and approve the record in the console.
- The run detail's label decides the path. "Node name reused" and "No causal association" allow only the record. A run held with a causal node can also be released by the taint.
- A record needs two security operators for either of those labels, and whenever the organisation's four-eyes rule is on; the second approves it in *Governance → Changes*. Local mode cannot show who the people are, so it refuses a two-person record. The audit row is `run.node.record`.
- "No prior holder" is accepted only for a run with no causal association, and never after a recorded name reuse.

### Revoked and gone

A revoked runner whose runnerd never returns leaves objects behind. Select them in the runs namespace by the labels runnerd stamps, `wardyn.managed=true,wardyn.runner-id=<runner-id>`. In this order:

1. For each run whose node is confirmed healthy or powered off, remove only `wardyn.dev/stop-proof` from its pods, with a JSON patch that carries a `test` op.
2. Confirm those pods are gone (NotFound, not merely Terminating).
3. Delete the per-run and keystore Secrets.
4. Delete the NetworkPolicies, last.

- Never clear the finalizer for a run on a partitioned node or one whose state is unknown. Its pods and policies stay until the node is confirmed powered off or returns.
- A reinstall refuses until the namespace is clean.

### A stop still held after the upgrade

An upgraded runner retries a held stop when it reconnects, from its own reads of the pod and its node. If the run is still held after that, the evidence does not prove the stop, and the run keeps its fence:

- Do not remove `wardyn.dev/stop-proof` or delete the run's pods, NetworkPolicies or Secret by hand. One read of the pod cannot show what the runner checks: that no earlier read showed a container ID, and that the node is the machine the run bound to.
- Release it only as [Sandbox node lost or partitioned](#sandbox-node-lost-or-partitioned) says: the `out-of-service` taint, or a node record, for the node states that section names.
- On any other node state the run stays held, with its Secret, until the runner can prove the stop.

## In-cluster services are unreachable

- Runnerd writes a hard deny into every proxy: the `svc` suffix and the cluster domain, the relay ClusterIP, runnerd's pod IP, `apiServer.peers` and `egress.hardDenyCIDRs`.
- The chart adds the apiserver's own addresses, read from the `kubernetes` Service's EndpointSlice at `helm install` and `helm upgrade`.
  - The read is Helm's `lookup` of the `kubernetes` EndpointSlice in `default`, so the installing identity needs `get` on `endpointslices` in `default`.
  - A render without cluster access adds none: `helm template`, and a GitOps tool such as Argo CD that renders with it, give an empty entry. Set `egress.hardDenyCIDRs` and `apiServer.peers` there.
- The deny is checked on the name and every resolved address before the `internal_hosts` lift, so declaring a host does not help.
- A run therefore cannot reach any in-cluster service, such as an artifact registry or a model gateway. Reach such a service by an external name or address outside the deny set, or host it outside the cluster.
- Set `egress.hardDenyCIDRs` to the cluster's pod and service CIDRs.
- An upstream proxy given as an address inside the deny is refused at boot. One given by a host name is still used: each run's proxy logs a warning when that name or its address is inside the deny.

| What you see or need | Fact |
|---|---|
| A denied request in the audit | The row's rule source is `builtin:private-ip`, with the class "an in-cluster name or address this runner denies to every run". There is no `hard_deny` rule source |
| An operator-authored gateway or trusted URL | Dialled by the runner path, not by agent egress, so the deny does not apply to it. An in-cluster model gateway you configure still works |
| An upstream proxy inside the cluster | It voids this protection. A name the proxy cannot resolve locally gets only the name and suffix check, and the upstream proxy can resolve it to an in-cluster address |

- Do not point the runner's upstream proxy (`--upstream-proxy` or `WARDYN_UPSTREAM_PROXY`) at an address inside the cluster. Runnerd refuses it at boot when the address is a literal IP inside the hard deny, and names the address. A host name is not checked at boot.

## What the kind conformance run proves

`scripts/k6-kind-conformance.sh` (`WARDYN_TEST_K8S=1`) is the proof.

The isolated-pool case runs in the CC3 pass of the [sandbox qualification](kubernetes-agent-sandbox.md): on a tainted, labelled worker with Kata, a CC3 agent pod must land there while its proxy and a CC1 run do not.

- It builds a kind cluster of one control plane and two workers on Calico, and installs this chart with its rendered Role against a fake organisation.
- It runs [`test/k6`](../../test/k6/k6_test.go) under runnerd's own ServiceAccount token, never cluster-admin.
- It runs on the 1.31 floor (`kindest/node:v1.31.4`) and on `kindest/node:v1.35.0`, in the nightly workflow. The table groups the cases with an operator-visible result.

| Case | What it shows |
|---|---|
| In-cluster runnerd boot | The chart Role, access review, foreign-object scan, kubelet floor, relay listen and relay source probe pass on Calico |
| Rendered Role | A pod naming runnerd's ServiceAccount is refused; seven denials hold under runnerd's token |
| Keystore | Set (create, then replace), Get and Delete work under the own-namespace Role |
| Finalizer semantics | A force delete leaves a finalized object held; a patch with a wrong UID or stale version is refused |
| Normal stop | `StopProxy` ends in the `terminal` arm with a causal association |
| Pod IP reuse after stop | A stopped proxy's IP is released and a later proxy that receives it starts; an IP still fenced for another run is refused |
| Bind and delete, serial and overlapping | Both winning orders were observed on each kubelet: delete-first gives arm `unbound_deleted`, bind-first gives `never_initialized`, `main_never_started` or `terminal` with a causal association |
| Never initialised | An image pull that fails, and a cancel during the pull, both complete |
| Restart while unbound | A restart between the unbound read and the bind keeps the run causal |
| Crash gaps | A crash between steps of `StopProxy`, label teardown and the orphan sweep finishes after restart |
| Hard deny in proxy config | `svc`, the cluster domain, the relay ClusterIP and the apiserver are in the proxy's `hard_deny` |
| Retained-policy probe | A pod held for deletion, and one whose finalizer was stripped, make 0 connections through the retained policy on kind's Calico |
| Node name reuse | A pod GC mark and a reused name are recorded on the tick, and `StopProxy` is refused |
| Drives kept on the runner | A kept read-only claim mounts read-only and a write fails; a drive in another namespace and a managed drive are refused before any pod; a pod mounts a named claim without claim access |

The bind and delete cases are the release gate for the unbound-pod arm.

The run did not cover:

- Cases that need an organisation hub session, which the fake organisation does not provide. They are a renew through the relay, the proxy's self-lapse end to end, and a hard-denied agent request.
- The same missing hub hides restart fence replay, sink re-registration, the organisation-triggered sweep, keystore deletion on revoke and an in-flight request across the 3-second drain. These have unit tests only.
- Placement by trust class for an organisation runner and the refusal for a personal runner.
- Enforcement on a CNI other than Calico on kind, or a managed cloud's control plane.
- Two kubelets under one Node name, or a holder acting on a stale snapshot. Both are unsupported; the operator requirement above stands in for them.
- Whether a provider names replacement nodes freshly. Check your provider's documentation; Wardyn makes no claim about any provider's default naming.

## Residuals

| # | Residual |
|---|---|
| R1 | Organisation-runner evidence stays `runner_asserted` |
| R3 | With runnerd down, agents run without network until runnerd returns or the pod deadline arrives |
| R4 | If the runner namespace's CNI does not enforce policy, the relay and sink ports are reachable in-cluster. The relay carries ciphertext and the sink needs a per-run key |
| R9 | `ipBlock` versus pod-IP semantics, and policy enforcement for a pod marked for deletion, depend on the CNI |
| R10 | A proxy that lapses or exits ends its run, with no revive |
| R11 | A pod that cannot be confirmed stopped may serve cached-policy egress until its proxy deadline |
| R12 | Clusters that rewrite pod-to-ClusterIP source addresses are unsupported |
| R14 | The ServiceAccount lists every Node and patches pods in its runs namespace |
| R16 | Reusing a Node name for another machine while a run's pods remain is unsupported |
| R17 | A proxy pod given an address still fenced for an earlier run is replaced up to twice; the run fails only if every try gets one. Until that stop is confirmed, the cluster may hand the address out again. |
| R18 | Any claim in a runs namespace can be mounted by a pod created in that namespace, by any runner that serves it; runnerd's own runs mount only Wardyn-named claims |

- All residuals, with the rejected alternatives: [the design note](../design/0.9/k8s-runnerd.md#residuals).
