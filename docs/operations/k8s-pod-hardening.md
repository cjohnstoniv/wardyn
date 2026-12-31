# Pod hardening on Kubernetes

Three opt-in settings harden the pods Wardyn creates, and the setup status reports the host-level state around them. All three are off by default, and off changes nothing.

| Setting | Chart value | What it does |
|---|---|---|
| `WARDYN_K8S_USER_NAMESPACES` | `k8s.userNamespaces.enabled` | CC1 agent and proxy pods run with `hostUsers: false` |
| `WARDYN_K8S_READONLY_ROOT` | `k8s.readOnlyRoot.enabled` | a read-only root filesystem on the release's agent images, matched by digest |
| `WARDYN_K8S_READONLY_ROOT_IMAGES` | `k8s.readOnlyRoot.images` | digests of agent-claude-code or agent-full images you build from this release's recipe, listed as `<name>@sha256:...` |
| `WARDYN_K8S_READ_NAMESPACE_LABELS` | `k8s.readNamespaceLabels` | the setup status names the runs namespace's Pod Security level |

## User namespaces

With `hostUsers: false` a pod's root and its other ids map to an unprivileged range on the node, so a container escape lands as nobody. Wardyn sets the field itself on the pods it builds: the CC1 run's agent pod (so its extra containers and its exec container too, which share the pod) and its proxy pod. The agent-sandbox template guard is unchanged: a SandboxTemplate that sets `hostUsers` is still refused, and the read-back of the controller's pod holds it to Wardyn's value.

CC2 and CC3 runs, VM runs, MCP server sandboxes, warm-pool placeholders and the canary, image-check, probe and move helper pods are unchanged. The setting is for CC1 only, and is not offered together with the SPIRE mount (`k8s.spiffe`), whose CSI volume no probe covers.

### What the cluster needs

- Kubernetes 1.30 or later with the `UserNamespacesSupport` feature gate (on by default from 1.33, GA in 1.36). An API server that does not know the field drops it silently; Wardyn reads the probe pod back and treats a dropped field as a failure.
- A node runtime that supports it: containerd 2.0 or later with runc 1.2 or later, or CRI-O with crun.
- Linux 6.3 or later on the node, and a filesystem the kubelet can mount idmapped.

### How Wardyn qualifies it

The project has not qualified user namespaces on a live cluster. On the kind cluster of its `conformance-k8s` CI job (Kubernetes 1.37.0) the runtime could not mount `/sys` in a pod's user namespace (`operation not permitted`), so the probe failed and boot was refused, as it must be. Qualify them on your own nodes with the probe below.

At boot, with the setting on, Wardyn creates one throwaway probe pod in each runs namespace, with the deployment's own placement (`k8s.sandbox.*`) and the default runtime. It asks for `hostUsers: false`, mounts a disk emptyDir, a memory emptyDir and a downward-API volume, and runs `wardyn-proxy -userns-probe`, which exits 0 only if its uid and gid maps are a user namespace's and every writable volume takes a write. The pod is deleted afterwards.

- A probe that fails refuses to boot, naming the namespace and the reason (the runtime could not start the pod, the node refused it, the API server dropped the field, or a volume failed).
- A run with a drive is probed per storage class, the first time a run asks. The probe mounts a generic ephemeral volume of that class, which the cluster creates and deletes with the pod, so wardynd needs no claim verbs for it.
- A pass is kept until restart. A failure is kept for 10 minutes, then the next run probes the class again. A cancelled dispatch or a read error on the probe pod is not kept, and concurrent first runs of one class share one probe.
- For a managed drive the probe pod carries the run pod's security context (the agent container's user and the pod's `fsGroup`) and writes to the volume. For a pre-provisioned share the run pod gets no `fsGroup`, so the probe only mounts a volume of the share's class and lists it; it is never written.
- A class that fails refuses the run with the class named. A class with no dynamic provisioner leaves the probe's claim Pending, so that probe waits the full 2 minutes and then fails. A pre-provisioned claim with no storage class cannot be probed and is refused.
- Each qualification is its own probe, keyed by the runs namespace, the RuntimeClass the run's pod uses (none for CC1 today), the architectures its image is limited to, and for a drive the storage class and whether the claim is managed. The probe runs under that placement and records the node it ran on.
- A pod with `hostUsers: false` is held to the nodes its probes passed on, by required node affinity on the node's name (`matchFields` `metadata.name`, since the hostname label can differ), one term per node, added to every term of the placement. The agent pod and a moved run's helper pod take their own identity's node, the proxy pod the boot probe's. User-namespaced runs therefore schedule on those nodes only. Probing every eligible node is not available yet.
- With `k8s.readNodes` on, a pass whose node is gone or cordoned is dropped and probed again at the next run. Without it the runner cannot see nodes and holds one node per identity until wardynd restarts; restart to re-probe. A pod whose node is gone stays Pending rather than land on an unqualified one, and a drive already bound to another node or zone cannot be used with it.
- A moved run (a move import) takes the same decision and hardening as a new run, and its replacement proxy follows its agent.
- A kept run's replacement proxy takes the setting its agent has. A namespace whose boot probe passed and whose later probe is refused or has expired is probed again on the next create, import or revive.
- A kept run's agent stays pinned to the node it was created on, since a revive rebuilds the pod from the Sandbox's template. If that node is replaced, a revive pins the new proxy to a qualified node but not the agent, which stays Pending.
- Without `k8s.readNodes`, a pod pinned to a gone node reads as waiting for room, and with a capacity wait set it waits that full period before the start fails. With it, a pod that no node's placement allows is not counted as waiting for room, so only the start timeout applies.

The setup status shows `k8s_user_namespaces` once the probe has passed.

### What the hosted tests cover

`test/conformance/userns_k8s_test.go` runs against a real cluster in the `conformance-k8s` job. On a cluster that qualifies it creates a run with extra containers, a custom image and a PVC-backed drive, and checks that the agent pod, the proxy pod and the exec container run in a user namespace (a uid map that does not map root to the host's root). On a cluster that does not qualify it checks that boot is refused with the typed refusal and that the default driver is unchanged. The `conformance-k8s` job's kind cluster does not qualify, so that job proves the refusal; `WARDYN_TEST_K8S_USERNS=require` makes a cluster built to qualify fail the test when it does not.

## Pod Security level

The chart never creates or labels the runs namespace, so its Pod Security level is yours. Wardyn's agent, proxy and canary pods meet `restricted`: no privilege escalation, every capability dropped, a RuntimeDefault seccomp profile, non-root. Label the runs namespace:

```
kubectl label namespace <runs namespace> pod-security.kubernetes.io/enforce=restricted
```

The proxy pod sets one sysctl, `net.ipv4.ip_unprivileged_port_start=53`, so its non-root container can bind the DNS listener. It is on Pod Security's allowed sysctl list at every version, so `baseline` and `restricted` admit the proxy pod. `test/conformance/pod_security_k8s_test.go` creates a run under `restricted` at the latest version and at v1.30, and under `baseline`.

With `k8s.readNamespaceLabels` on, the chart grants `get` on the runs namespace by name and the setup status's `k8s_pod_security` row reads `enforce` and `enforce-version`: ok at `baseline` or `restricted`, a warning for no label or `privileged`, and "unreadable" if the read is denied. It never blocks setup.

## Read-only root filesystem

An agent writes well outside the three scratch mounts a disk budget adds (`/tmp`, `/home/agent/work` and `/home/agent/.cache`): its home, its tools' state and temporary paths differ per image, and an image that was never run read-only fails on its first write. So the setting applies only to the release's own agent images, each run read-only before the release listed its digest, and every other image is unchanged.

An image qualifies by its digest, in any registry: a mirror that serves the same digest gets the same treatment, because a digest names the content. A tag alone never applies, nor does a digest the release did not list. The run's image carries a digest when [image admission](image-signature-checks.md) pins it at run create, or when `WARDYN_AGENT_IMAGES` names the image with one.

A qualifying agent container, and the exec container that copies its mounts, set `readOnlyRootFilesystem`. `/tmp`, `/var/tmp` and the home stay writable, each an emptyDir of the pod's own. The home starts as a copy of the image's own home, made by an init container from the same image (`wardyn-home-seed`) at each pod start, so the files the image ships there are present. Changes to it are lost when the pod ends, as they were with an empty home. The proxy pod is not changed.

The release publishes agent-base, agent-codex-cli and agent-aws-sso, and lists their digests itself, after running each read-only on an amd64 and an arm64 runner. It does not publish agent-claude-code or agent-full. To run one of those read-only, build it from this release's recipe (`make agent-image-full` builds both), push it to a registry your cluster pulls from, and list its digest under its name in `WARDYN_K8S_READONLY_ROOT_IMAGES` (chart `k8s.readOnlyRoot.images`), for example `agent-full@sha256:...`. Wardyn then applies that image's recipe: the same writable paths and home copy as above. The list never sets a path, and an entry with another name or a malformed digest stops the start. A digest you list is your statement that the image was built from this release's recipe; an image built from other sources may write outside the recipe's paths and have those writes refused. In agent-full, cargo's registry and installed binaries live under `/home/agent/.cargo`, in the writable home.

`test/conformance/readonly_root_k8s_test.go` runs the writable mounts and the read-only flag on a real node, with the conformance agent image, which is kind-loaded with no digest and so is qualified through a test-only setting of the driver, never an operator setting.

The full nightly also builds agent-claude-code and agent-full from this release's recipe, never pushes them, loads each into a kind cluster and runs the same test on it read-only, with that image's writable mounts and home copy (the `kind-readonly-root-operator-images` job in `.github/workflows/nightly.yml`, amd64 only). Those two jobs are not part of a release candidate's gate.

## Docker

Docker's user namespace remapping is the daemon's setting (`userns-remap` in `daemon.json`), and Wardyn only reads it. The setup status's `docker_userns_remap` row says whether it is on. With it on, a drive or host folder bind-mounted into a run must be writable by the mapped id range, not by the agent's uid 1000.
