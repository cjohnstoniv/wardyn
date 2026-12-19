> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Kubernetes: known gaps

- The `k8s` runner substrate ([`deploy/helm/wardyn`](../../deploy/helm/wardyn), `k8s.enabled=true`, [`internal/runner/k8s`](../../internal/runner/k8s)) is a separate confinement substrate from the Docker Compose path (L1/NetworkPolicy-backed vs. Compose's L0 structural one).
- Most of this document applies to both; the table below is what the Kubernetes substrate does not do.

## Gaps

- None of these are silent: the mount and BYOI gaps fail the run closed with a named error, and the resource-cap gaps log a warning naming what is unenforced.
- A sandbox is two pods, an agent pod and a proxy pod. Each run gets two NetworkPolicies: the agent pod may reach only its proxy pod, and the proxy pod accepts connections only from the agent pod.

| Gap | Status | What happens | Why, or what to do |
| --- | --- | --- | --- |
| No BYOI or devcontainer builds | Refused | A `wardyn-byoi/`-prefixed image ref is refused before any pod is created. `WARDYN_ENVBUILD` devcontainer builds are Docker-only too, whatever `k8s.enabled` says. | Ephemeral containers can't honor the selftest-then-task double-exec BYOI needs ([`internal/runner/k8s/errors.go`](../../internal/runner/k8s/errors.go)'s `errBYOIUnsupported`, [`internal/runner/k8s/exec.go`](../../internal/runner/k8s/exec.go)). |
| No `local_dir` or host-path workspace mounts | Refused | A policy with any `WorkspaceMounts` entry fails the run closed with a named error ([`internal/runner/k8s/sandbox.go`](../../internal/runner/k8s/sandbox.go)'s `errMountsUnsupported`). Git-clone workspaces (`WorkspaceRepos`) are unaffected. | A pod has no path back to a directory on wardynd's own host, so there is nothing to stage. A model provider's credential injection and the Bedrock AWS SSO exchange happen at `wardyn-proxy`, so they work unchanged on Kubernetes. |
| No in-sandbox DNS | By design | Every sandbox pod is `DNSPolicy: DNSNone` with its own proxy pod as the single nameserver. The proxy answers every query `REFUSED` but `AAAA` for its own name, `wardyn-proxy`, which gets an empty answer and no row ([`sandbox.go`](../../internal/runner/k8s/sandbox.go), [`dns_audit.go`](../../internal/egress/proxy/dns_audit.go)). | Only the `wardyn-proxy` pod resolves hostnames, as on the Compose substrate. Its `run.dns.query` rows are capped at 64 a second per proxy; excess rows, including folded repeats, are dropped and counted in the proxy's warning. |
| No per-pod PIDs limit | Not enforced | A run's `ResourceLimits.PidsLimit` is accepted but not enforced; wardynd logs a warning naming the run id each time. | Kubernetes has no per-container pids resource. Set the node-level kubelet `podPidsLimit` (or your distribution's `SystemReserved`/`KubeReserved` PID accounting) as a cluster-wide fork-bomb backstop. |
| No revive or restart with current limits | Refused | For a running run, `POST /runs/{id}/revive` answers 409, and `POST /admin/runs/restart` ("Restart with current limits") answers 200 with each run `ok: false`. Both carry reason `revive_unsupported` and change nothing. | A running run's proxy is never replaced. A server-cluster run lost in an outage is kept and revivable, except on a namespace not proven or when started before 0.11.0-rc.4: [Kubernetes keep](run-lifetime.md#kubernetes-keep-revive-restart-and-pause). With keep on, see [keep and revive](kubernetes-agent-sandbox.md#keep-and-revive). |
| Live egress edit | Partial | `PATCH /runs/{id}/egress` adds the edit's hosts to the proxy's deny list; the proxy refuses them at once. If the list grew, proxied connections close; connections to its DNS listener, which forwards nothing, stay open. The answer waits for its readback. | The proxy is narrowed in place, not replaced: without keep the substrate replaces no proxy. An edit applies only its own hosts, not governance changes made since the run started. |
| Live egress edit that needs a new proxy | Refused | `409 egress_edit_unsupported`, and nothing changes, for a run started before 0.10.0-rc.20, an older proxy image or a Kubernetes runner older than 0.10.1. So is an edit that takes away a credential lane, `via_org` route, MCP server or intercepted host. | Start a new run with the narrower policy. [Live egress edit](run-lifetime.md#live-egress-edit) lists every case, and when the deny list can be lost. |
| Ground-truth sensor | Opt-in | `groundtruth.k8s.enabled` runs a DaemonSet that ties your Tetragon's events to runs ([`cmd/wardyn-tetragon-ingest`](../../cmd/wardyn-tetragon-ingest)). Off by default. | Wardyn ships no Tetragon and does not verify its events. Gaps: gVisor and Kata runs are invisible to host eBPF, and no live-Tetragon test exists yet. See [Ground truth on Kubernetes](kubernetes-ground-truth.md). |
| A default-deny NetworkPolicy already in `k8s.runsNamespace` | Refused | wardynd refuses to boot, unless the canary pod ran and could not connect. | See [the egress canary](#the-egress-canary). |
| NetworkPolicy stops being enforced after boot | Refused for new sandboxes | The canary re-runs every 10 minutes; the first check that shows egress through a deny-all policy refuses new sandboxes in that namespace. Running sandboxes keep running. | Fix the CNI; see [re-checks after boot](#re-checks-after-boot). |
| The proxy's DNS rule covers only `kube-dns` pods in `kube-system` | Partial | The per-run proxy NetworkPolicy admits DNS to its address range (cloud-metadata address excluded) and to pods labelled `k8s-app=kube-dns` in `kube-system` ([`internal/runner/k8s/sandbox.go`](../../internal/runner/k8s/sandbox.go)). | GKE Cloud DNS, NodeLocal DNSCache on the host network and DNS outside `kube-system` (OpenShift) need an operator-supplied NetworkPolicy. A No network run's proxy has no DNS rule. |
| `replicas` stays 1 unless `ha.enabled` is set | Partial | HA is supported on Kubernetes only. | See [High availability](../OPERATIONS.md#high-availability) for what the replicas share, what stays per replica (caps multiply by the replica count) and the residual risks. With registered runners set `WARDYN_PEER_URL`, or keep one replica: [what a second replica still hits](high-availability.md). |
| NetworkPolicy on a Kata pool | Checked on your cluster only | CI checks the gVisor class on kind; the project has not checked a Kata pool. | See [each pinned class](#each-pinned-class). |
| A Service address an MCP relay cannot use | Refused | A server's sandbox is not created when the cluster gives its Services a loopback, link-local, multicast or unspecified ClusterIP. | The relay refuses those addresses. The Services stay until the run ends. |
| Managed drives (`k8s_pvc`) on an organisation runner | Refused | A runner mounts only a claim an administrator created and kept on it ([Drives kept on this runner](k8s-runners.md#drives-kept-on-this-runner)). | A managed claim needs `create` in the runs namespace, which runnerd's Role does not hold. |

- In place of a revive, a run whose proxy is out of date is stopped and a new run started ([run lifetime](run-lifetime.md)).

## What No network guarantees on Kubernetes

- At the proxy: every request from the sandbox is refused (`policy:no-network`), and the proxy opens no connection for it.
- Proxy DNS: every query gets `REFUSED` and a `run.dns.query` row, except an `AAAA` for the proxy's own name, `wardyn-proxy`, which gets an empty answer and no row. The proxy's own calls to Wardyn go on: the request and DNS rows, approvals and the policy readback.
- At the agent pod: its NetworkPolicy lets it reach only its proxy pod, the same for every run.
- At the proxy pod, where the egress canary shows NetworkPolicy enforced and neither `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` nor `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY` admitted the namespace: its NetworkPolicy allows egress only to Wardyn.
- On a server, the one peer is wardynd's pods on the internal port, with Wardyn's internal address pinned in the proxy pod's hosts file and no DNS rule. On a runner, it is `wardyn-runnerd`'s relay and sink ports. The proxy pod stays: it is the run's only link to Wardyn.
- Under either override, No network is enforced by the proxy only. The run's `run.dispatch` audit row says so: `no_network_isolation` is `proxy_only`, and `network_policy` is `netpol_not_enforced` or `netpol_ambient_acknowledged`.
- `network_policy` is `netpol_not_proven` when the namespace's verdict changed during the create, and `not_proven` when a Kubernetes runner sent nothing, as one older than this release does. The row comes from a server of this release; a missing row proves nothing on an older runner.
- The proxy pod reaches Wardyn through a pod-selector peer behind a Service address, so your CNI must match NetworkPolicy peers after Service translation. On one that matches before, the run fails about a minute after it starts, unless Wardyn reads the proxy as older than 0.10.0-rc.18 (below).
- That failure says the proxy did not confirm the policy it loaded and names this cause, and its `run.policy.unconfirmed` audit row has reason `deadline`. Use a CNI that matches after translation. Wardyn's Kubernetes conformance suite checks this on Calico.
- A run Wardyn keeps is marked lost, or stays lost, without that hint.
- Where Wardyn reads the proxy as older than 0.10.0-rc.18, nothing waits for its confirmation, so that failure does not happen. The run is ended or marked lost when its run token lapses, about 65 minutes later, without that hint.
- On a server, Wardyn reads the proxy image's release tag; on a runner, the runner's reported version. A version it cannot read, such as a proxy image pinned by digest only, is still waited for, and that run fails as above.
- NetworkPolicy allows add up. Another policy in the runs namespace, or a cluster-wide policy your CNI applies, that selects the proxy pod and allows more widens it. Keep such policies off pods labelled `wardyn.managed=true`.
- On a server, Wardyn's internal address must resolve to exactly one IP from wardynd's pod. A dual-stack Service with two is refused, and the run does not start.
- A No network run on a server without `WARDYN_K8S_CONTROL_PLANE_NAMESPACE` and `WARDYN_K8S_CONTROL_PLANE_POD_LABELS` is refused too. The chart sets both.
- A run on a Kubernetes runner older than this release keeps the proxy-level guarantee only.
- A live egress edit of a No network run is refused with `409 egress_edit_no_network`, on every substrate: it has nothing to narrow.

## The agent-sandbox backend

- The optional agent-sandbox backend is off by default. It has its own limits: server mode only, no pause in place or `linux_vm`, revive only with keep on, and a trusted controller with cluster-wide pod rights.
- Warm pools work on both backends: [Kubernetes: warm pools](kubernetes-warm-pools.md).
- Details: [Kubernetes: the agent-sandbox backend](kubernetes-agent-sandbox.md).

## The proxy's DNS peer

- The peer is fixed to `kube-system` and `k8s-app=kube-dns`; no chart value changes it.
- If your DNS pods carry other labels, it matches nothing and DNS falls back to the broad rule.
- Check with `kubectl -n kube-system get pods --show-labels`.

## Killing a run

- A kill deletes the run's pods and waits up to 25 seconds for them to go; the network policies and the per-run Secret stay until they have.
- If every pod is already terminating when the wait ends and no other kill step failed, the kill answers 202 with `teardown` `confirming` instead of a failure. The run is `KILLED`. Wardyn revokes the run's credentials; a revoke step that failed or is still owed is a `run.revoke` `failure` row.
- Wardyn retries the stop in the background and writes one `run.kill.confirm` row per confirm, within 60 seconds of the kill; a kill made on the same server replica while one runs adds none.
- A `success` row means the stop was confirmed, and clearing the sandbox ref is attempted then.
- A `failure` row means it was not confirmed within the window. A child run's stop still being confirmed can also cause it. Neither row says whether the run's own ref is cleared.
- Once the pods are gone, the label sweep removes the Secret and the NetworkPolicies.
- The next daemon start tries again to clear a ref still held; it can skip or fail. A repeat of the kill completes it at once.
- A pod that is not terminating, or a Kubernetes API error, still answers 500 and the kill can be retried.
- So does a kill whose pods are terminating when another kill step fails, such as a credential revoke. Its `run.kill` row is a `failure` that still carries `sandbox_stop` `confirming`, and no confirm starts, except for a member's drive fill that ended its own run: it starts the confirm whatever it answered, also when another step failed.
- On a Kubernetes runner, the kill deletes the proxy pod and waits up to 25 seconds for proof that it stopped, then does the same for the agent pod.
- On a Kubernetes runner, the kill answers 202 with `teardown` `confirming` when both pods were deleted and only that proof is missing, or both are proven stopped and every pod left is terminating. The confirm then runs as above.
- A kill on a Kubernetes runner still answers 500 when its two waits together outlast the kill's 30-second budget, because the runner answers too late. A slow proxy pod with an agent pod proven stopped quickly can still answer 202.
- It also answers 500 when both pods have passed their delete bounds without that proof (`pending_delete`), on a Kubernetes API or runner error, and on an older runner.
- A pod no later read can prove stopped answers 500 too:
  - No record or taint releases a pod that went without that proof, or whose name now holds another pod.
  - A changed node record needs a new record, and a reused node name a two-person node powered off record. A taint releases neither.
  - A person's record, or an out-of-service taint on the pod's causal machine, releases a different execution, a pod the pod garbage collector marked, or a container no tier can ever bind.
  - A pod with no causal node has no machine to taint. When its main containers never started, or a container no tier can ever bind, only a person's record releases it.

## Eviction, priority and run count

- **Eviction and priority.** Sandbox pods take `k8s.sandbox.priorityClassName` and `k8s.sandbox.podAnnotations` (`WARDYN_K8S_SANDBOX_PLACEMENT`, [docs/ENV.md](../ENV.md)).
- Placement metadata cannot override the reserved labels (`wardyn.managed`, `wardyn.run-id`, `wardyn.component`) the run NetworkPolicies select on: wardynd refuses to boot, naming the key.
- Wardyn sets no `cluster-autoscaler.kubernetes.io/safe-to-evict` annotation by default. `"true"` lets the cluster autoscaler evict a pod mid-run when it scales a node down, which ends a live run; `"false"` keeps the node up while a run is on it.
- **Run count.** `WARDYN_MAX_CONCURRENT_RUNS` caps how many non-terminal runs the deployment holds ([docs/ENV.md](../ENV.md)); it bounds the pods a deployment can ask for, not what a node can fit.

## `DiskMiB`: enforced by eviction, not a quota

A run's `disk_mib` is the agent container's `resources.limits[ephemeral-storage]` and the `sizeLimit` of three `emptyDir` volumes ([`internal/runner/k8s/naming.go`](../../internal/runner/k8s/naming.go)'s `ephemeralScratchVolumes`): `wardyn-tmp` at `/tmp`, `wardyn-work` at `/home/agent/work`, `wardyn-cache` at `/home/agent/.cache`.

- The ephemeral container that runs an autonomous (task-mode) agent copies the main container's mounts ([`internal/runner/k8s/exec.go`](../../internal/runner/k8s/exec.go)), so writes to those paths land in volumes the kubelet counts as the pod's local ephemeral storage.
- An interactive run's agent runs in the pod's main container, so the kubelet counts its whole writable layer, `$HOME` and toolchain caches included. Size an interactive run's budget for its caches too.
- The three `sizeLimit`s are one budget: `emptyDir` usage counts toward the pod's `ephemeral-storage` total, so filling every volume partway still evicts.

> [!WARNING]
> A `default_disk_mib` or policy `disk_mib` binds an autonomous Kubernetes run. Size it for the clone, installs and toolchain caches, or a run is evicted with its in-flight work lost.

### What is still OUTSIDE the cap

| Outside the cap | Detail |
| --- | --- |
| The rest of `$HOME` | `/home/agent/go` (GOPATH itself is unmoved, so installed tool binaries under its `bin/` stay reachable; only `GOMODCACHE` moved under the cache volume) and `~/.cache/pip` |
| Dotfiles | `~/.wardyn`, `~/.ssh`, `~/.claude` |
| Other paths | `/opt/rust`; any authored `workspace_repos` or ephemeral-source target outside `/home/agent/work` — an authored target may legally sit at `/work`, `/workspace` or elsewhere under `/home/agent` ([`internal/runner/mount.go`](../../internal/runner/mount.go)'s allowed target prefixes) |

- Nothing is mounted at `/home/agent` itself: a volume there would shadow each image's baked `.bashrc` and swallow the reserved drive target `/home/agent/drive`.
- The cache volume starts cold: an `emptyDir` at `/home/agent/.cache` shadows the full image's pre-created `/home/agent/.cache/go-build` ([`deploy/images/full/Dockerfile`](../../deploy/images/full/Dockerfile)), so the Go build cache is rebuilt from empty.
- The volumes are writable without `FSGroup`: the kubelet creates an `emptyDir` root-owned but `0777`.

> [!NOTE]
> **What the proof does not cover:** the kind conformance evidence is from the busybox conformance-agent image on runc (CC1), and `emptyDir` metering of ephemeral-container writes is unmeasured under gVisor and Kata. The live kind SSO walk exercises a real `agent-run` boot (the aws-sso sign-in sandbox and a real claude-code run) on the `emptyDir`-backed `/tmp` and `/home/agent/work`, on runc. It is manual and self-skipping, not CI.

### The mechanism's remaining gap

1. **Enforcement is by eviction, not a quota.** The kubelet kills the pod once it exceeds the limit. In-flight work is lost, and the agent never sees `ENOSPC`, so it cannot flush or fail gracefully.
   - The completion watcher and restart reconciler recognize a terminal pod even if Kubernetes never publishes the agent container's exit status. An unknown agent exit is a failed run; a recorded agent exit keeps its actual result.
   - Run finalization then revokes credentials and tries to remove the run's sibling objects. These are the proxy pod, which still runs with its resolved upstream credentials, and the per-run Secret holding the run token, the MITM CA key and any injected git token.
   - A failed cleanup is retried by the control plane's orphan sweep ([`internal/api/reconcile.go`](../../internal/api/reconcile.go), implemented by [`internal/runner/k8s/lifecycle.go`](../../internal/runner/k8s/lifecycle.go)'s `SweepOrphanedSandboxes`) on the next boot and on its cadence after. Candidates must be past `undispatchedGrace`, cleanup can take longer while the Kubernetes API is unavailable, and a user drive's claim is never touched.
   - A stop or kill of a run whose agent pod is already gone removes the siblings itself, because the sandbox ref is the agent pod name.
   - The sweep finds runs by their pods' and NetworkPolicies' labels, so a run whose agent and proxy pods are both gone (a deleted node takes them together) is still found. It deletes that run's Secrets by label without reading them; the chart grants no read of Secrets.
2. **The kubelet measures periodically** (about 10 s), so a fast burst can overshoot the limit before the next tick catches it.
3. **With neither a policy-authored `disk_mib` nor a `default_disk_mib`** on the deployment's storage provider, a run's `disk_mib` is absent and both `ephemeral-storage` keys stay off the pod. Node-level eviction, a cluster-wide bound rather than a per-run one, is then the only limit, the same shape as the PIDs gap.
   - Whenever a limit is set, the agent container also carries an `ephemeral-storage` request of 256Mi, or the limit when that is smaller. Kubernetes copies an unset request from the limit, so without it the scheduler would inherit the org's whole ceiling.
   - On a node whose allocatable ephemeral storage is already short of that request, a run that sets a cap can sit `Pending` on "Insufficient ephemeral-storage".

## The `enforcement` vocabulary (shared with user drives)

User drives and `disk_mib` report the same `enforcement` values, `types.StorageEnforcement`:

| Value | Meaning |
| --- | --- |
| `filesystem` | A quota binds it |
| `eviction` | The kubelet kills the pod |
| `request` | A volume request; the storage class decides |
| `external` | Somebody else's quota binds it |
| `none` | Nothing binds it |

- A drive is `request` on a managed claim and `external` on a share.
- `disk_mib` is `filesystem` on a Docker host whose storage driver can enforce a per-container quota, `eviction` on Kubernetes, and `none` on a Docker host whose driver cannot. `none` covers two outcomes ([`internal/runner/docker/hardening.go`](../../internal/runner/docker/hardening.go)'s `applyDiskQuota`):
  - A driver that takes no size option (`vfs`, `fuse-overlayfs`) runs the run uncapped with a warning.
  - On overlay2 over a filesystem other than xfs with `pquota`, a size the run's policy wrote is refused and the run fails closed. A size that came from a request or a default runs uncapped with a warning.

> [!NOTE]
> Wardyn never enforces a drive's size itself. On Kubernetes the size is the volume request and the storage class decides whether it binds — block disks do, network-share provisioners do not. On Docker a managed drive has no byte cap, the same gap disk_mib has. A share is bounded by its own quota. The size you see is the allocation, not a guarantee.

## MCP servers in their own sandbox

- Each MCP server that starts from a command gets two pods, the server and its own proxy, two Services, a Secret and two NetworkPolicies. Each run with one also gets two NetworkPolicies: one lets the run's proxy reach the relay, and one denies all traffic to the run's MCP pods.
- It needs a server deployment, not a runner, and a NetworkPolicy canary that proves enforcement. An acknowledged or unenforced namespace refuses it, whatever `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` says.
- The runs namespace's ResourceQuota counts each MCP pod and its proxy pod.
- When that quota is full, the server's start fails, and the server shows that failure.
- The Services' ClusterIPs must not be loopback, link-local, multicast or unspecified addresses, the ones the relay refuses.

## The egress canary

wardynd runs the canary at boot in every runs namespace, then again every 10 minutes.

A pre-existing default-deny NetworkPolicy in `k8s.runsNamespace` refuses boot, with no override, unless the canary pod ran and could not connect.

1. Phase A applies no NetworkPolicy of its own; it only proves the cluster is reachable before phase B proves Wardyn's deny-all rule takes effect.
2. If the namespace already carries a default-deny policy from something else, phase A's pod is blocked too, and wardynd refuses to boot with an indeterminate verdict, indistinguishable from a genuinely broken cluster ([`internal/runner/k8s/canary.go`](../../internal/runner/k8s/canary.go)).

**Fix:** give `k8s.runsNamespace` a namespace with no ambient default-deny, or exempt Wardyn's pods from *that policy's own* `podSelector` (a `matchExpressions` entry with `key: wardyn.managed`, `operator: NotIn`, `values: ["true"]`).

> [!CAUTION]
> **Do not instead add a separate allow policy for `wardyn.managed=true`**: NetworkPolicy allows are additive, and both the agent and proxy pods carry that label. Such a policy widens every sandbox pod's egress past Wardyn's per-run deny+proxy-only policy ([`internal/runner/k8s/sandbox.go`](../../internal/runner/k8s/sandbox.go)) and flips the canary's phase B to "CNI does not enforce" — which in turn invites `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` and fully unconfined runs.

A managed, multi-tenant cluster may apply an ambient default-deny as its baseline.

- If the canary pod reached Running and its own connect exited with exactly 1 (not "never reached Running", not any other exit code), `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1` acknowledges that shape and boots anyway.
- That is never proof of enforcement, because phase B is skipped. The setup checklist's `k8s_egress_containment` row grades it `warn` ("acknowledged, not proven"), never `ok`.
- Only the exempt-the-podSelector fix gives real proof.

### Each pinned class

- The canary also runs for each class pinned to a RuntimeClass (CC2, CC3), under that RuntimeClass and its scheduling, so on the class's own nodes.
- It starts right after boot, then re-runs every 10 minutes; each phase waits up to 5 minutes. A create of a class not yet checked waits for it.
- A class not proven is withdrawn: it is not offered, and its creates are refused with the reason. The other classes keep starting.
- A class's canary pod runs at 250m CPU and 256 MiB, requests equal to limits (the general canary: 50m and 32 MiB). A VM runtime that sizes its guest from the pod's limits, such as AKS's `kata-vm-isolation`, then has room to boot it. The cluster adds the RuntimeClass's overhead, and the class's nodes need that much room at each check.
- A class canary pod that never starts has the cluster's `FailedCreatePodSandBox` message quoted in the refusal when the cluster reported one. If that failure keeps recurring for a minute with the pod still not running, the check ends. It proves nothing: a first check leaves the class withdrawn; a re-check of a proven class costs one strike of three.
- The setup checklist shows one `k8s_class_egress_containment:<class>` row per class.

### Re-checks after boot

- Each re-check runs the same two phases. A definite result changes the verdict at once: a check that shows egress through a deny-all policy refuses new sandboxes from that check on, and a check that proves enforcement allows them again.
- Only a check that cannot tell (an API error, a pod that never ran) waits: three in a row (about 30 minutes) make the verdict "not proven", so one flaky check never moves it.
- Under `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1`, a phase A pod that exits 1 waits too where a definite verdict stands, since a pod-network blip looks the same. Three in a row make "enforced" read "acknowledged", and "not enforced" read "not proven". Agent-sandbox mode refuses on "acknowledged", so `/healthz` reports it as `not_proven` there.
- Once a namespace's verdict is "not enforced" or "not proven", new sandboxes there are refused. Running sandboxes keep running; stop them yourself if they must not outlive the guarantee.
- `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1` still lets plain sandboxes start where the canary proved NetworkPolicy not enforced, as at boot. It never covers "not proven", and agent-sandbox creates (`WARDYN_K8S_AGENT_SANDBOX`) need proven enforcement whatever it says.
- After a CNI change, the next check sees it within 10 minutes. Restart wardynd, or the runner, to check at once.
- `/healthz` reports `network_policy` and `network_policy_checked_at`, the time of the check that produced that verdict; checks that could not tell, fewer than three, never move it. After a failed re-check the verdict is `refused` (not enforced, new sandboxes refused) or `not_proven`. With several runs namespaces it is the worst one's, with its own time. The `k8s_egress_containment` setup row shows the same.
- A Kubernetes runner reports its verdict when its session starts, and again after each re-check that changes the verdict or its time. On a runner, the refusal at create is what stops a new sandbox.
- wardynd's `/healthz` shows the worst of its own verdict and every connected runner's, with `network_policy_source` set to `runner` when it is a runner's. The setup row shows wardynd's own.
- Health reflects connected runners only. A runner's verdict reappears when it reconnects.
- `GET /api/v1/runners` shows each runner's own verdict and check time (`network_policy`, `network_policy_checked_at`), runner-reported. The console does not show them yet.
- A change on a runner writes a `k8s.netpol.update` row naming the runner. Its first verdict, when not `enforced`, writes `k8s.netpol.fail`.

The canary's verdict is on the admin setup page's Environment step (`GET /setup/status`, the `k8s_egress_containment` check). The same step holds the Fence/Wall/Vault tier matrix for every driver.