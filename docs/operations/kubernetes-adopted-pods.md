> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Kubernetes: pods your platform creates

- A platform's own controller (a Deployment, a Job, an operator) creates a pod in a namespace you name as governed. Wardyn holds the pod at admission, checks it against a run you created first, and releases it only if it matches.
- Once released, the pod's egress goes only through that run's proxy, and the run ends when the pod ends. Wardyn never edits the pod: the one change it makes is removing its own scheduling gate.
- The control plane's own Kubernetes only, on Kubernetes 1.30 or later. Never on a runner: the run's pool must place it on this server's own cluster, as the Organization pool the first boot makes does. No organisation or pool that requires session recording.
- Read [What Wardyn does not do](#what-wardyn-does-not-do) first. It is short and it is the cost of the design.

## What is claimed

- Tested in CI on kind, Kubernetes v1.30.0 (node image pinned by digest), Calico. The claims hold only while the CI job `conformance-k8s-agent-sandbox` is green on the release you run. It is not a required check. It runs on train pull requests, pull requests into a release branch and pushes to main.
- The job applies the chart's four admission policies, makes a governed namespace that enforces Pod Security restricted, and runs these cases from [`test/conformance/podadoption_k8s_test.go`](../../test/conformance/podadoption_k8s_test.go) against the real API server and CNI. It fails unless each passes; none may skip.

| Case | What it proves |
|---|---|
| `TestAdoptionVAPRefusesUngatedPod` | A platform user's pod create is refused without the gate, without the ticket, with a node, or labelled as the namespace canary |
| `TestAdoptionVAPRefusesDryRunUngated` | The same ungated create is refused as a dry run, which is how readiness proves the policy is bound and refusing |
| `TestAdoptionVAPGateRemoval` | The platform cannot remove the gate; wardynd cannot remove it while changing a label or dropping another gate; wardynd removing only it is admitted |
| `TestAdoptionVAPReleasedPodFrozen` | After release, a label, a `wardyn.dev/` annotation, a network attachment annotation, a container image or an init container image change is refused, and so is an ephemeral container or a resize |
| `TestAdoptionVAPNetworkPolicyOwner` | A platform user cannot create, change or delete a NetworkPolicy in the namespace |
| `TestAdoptionReadinessOnKind` | The namespace reaches ready, canary included; without the Pod Security label it is not ready within 40 seconds, and it is ready again once the label returns |
| `TestAdoptedPodEndToEnd` | A platform's pod is bound, released and started. Its proxy variables reach the run's proxy, which decides by the run's policy. Direct connections fail. `Wait` returns its exit code, and teardown leaves nothing of the run |
| `TestAdoptedPodRefusedNeverRuns` | A pod with the wrong image is refused, never leaves Pending, and is deleted by teardown |

- The job also checks each verb of the chart's Role in the governed namespace with `kubectl auth can-i` under a separate account, and the verbs it must not hold: `pods/exec`, Secrets and Services.
- The suite itself runs as the wardynd ServiceAccount, which is bound to cluster-admin there. So the Role is checked verb by verb, not end to end.
- Not tested: a CNI other than Calico, a Kubernetes version other than 1.30, and the `pods/resize` refusal, since this version does not serve that subresource.
- The cases run in a go test of their own in that job, after the suite, with a bound of their own. A step then fails unless each one passed. The agent-sandbox qualification does not run them.

## What you set

| Setting | Value |
|---|---|
| Chart | `k8s.adoption.namespaces: [team-a]`, with `k8s.enabled` and `k8s.rbac.create` on. Each name is a namespace that already exists, listed once, and is neither the runs namespace nor the release namespace. See the [chart README](../../deploy/helm/wardyn/README.md) |
| Environment | The chart sets `WARDYN_K8S_ADOPTION_NAMESPACES` and `WARDYN_K8S_ADOPTION_POLICY_PREFIX`. See [ENV.md](../ENV.md) |
| Pod Security | The namespace carries `pod-security.kubernetes.io/enforce=restricted`. Leave `enforce-version` unset or `latest` |
| Dedicated namespace | Nothing else runs there. Any pod that is not an adopted pod, and any NetworkPolicy Wardyn did not write, takes the namespace out of service |
| Start after read-back | `WARDYN_START_AFTER_READBACK` on, so the run's proxy is proven before the pod starts |
| Network | A CNI that enforces NetworkPolicy. Wardyn proves it with a canary in the namespace and will not boot without it |
| Where | The control plane's own Kubernetes. `wardyn-runnerd` refuses to boot with the setting |

- Turning it on installs four admission policies bound to each governed namespace, a Role and RoleBinding for wardynd there, and read access to the namespace's labels and to the four policies.
- The policies' names carry the release's full name, because the objects are cluster-scoped. Cluster-scoped objects are the part of the install that an administrator of the cluster can edit or delete.

## The run and the ticket

1. Create the run with `workload.kind: adopted`, the namespace and the containers the pod will have, each with a digest-pinned image and the most CPU and memory it may ask for. The request, its refusals and the answer are in [Adopted pods](../sdk.md#adopted-pods).
2. The `201` answers with `adoption_ticket` once. Keep it: it cannot be read again. Wardyn keeps only its SHA-256, and it is in no audit row and no kept answer.
3. Read `adoption.pod_requirements` from `GET /runs/{id}`. It lists the gate, the labels, the annotation, the RuntimeClass name and the two ConfigMap names.
4. Your controller creates the pod with exactly that. Wardyn waits up to the start deadline, three minutes by default, for a pod that carries the run's id and ticket.
5. Wardyn checks the pod, releases it, and waits until its containers run. `adoption.state` moves from `waiting` to `bound`, or to `refused`.

- A run takes one pod. A Deployment that recreates its pod gets a new pod that stays gated: create a new run for it.
- Create the run with no `Idempotency-Key`, since a kept answer would hold the ticket.

## What the pod must carry

| Field | Value |
|---|---|
| `spec.schedulingGates` | `wardyn.dev/adopt`. Other gates may stay; they stay after release too |
| `metadata.labels` | `wardyn.managed: "true"`, `wardyn.component: adopted`, `wardyn.run-id: <the run's UUID>` |
| `metadata.annotations` | `wardyn.dev/run-ticket: <the ticket>` |
| `spec.runtimeClassName` | The name in `pod_requirements.runtime_class_name`; none when it is empty |
| `envFrom` | A `configMapRef` to `wardyn-run-<run id>-env`, with `optional` false. It holds `HTTP_PROXY`, `HTTPS_PROXY`, their lower-case forms, `WARDYN_RUN_ID`, and `NO_PROXY` when the run sets one |
| Volume | An optional ConfigMap volume from `wardyn-run-<run id>-ca`, key `ca.pem`, with `optional` true. It exists only when the deployment has a CA to hand out |
| `spec.automountServiceAccountToken` | `false`, set explicitly |
| Containers | Exactly the declared names, each with the declared image, and `limits.cpu` and `limits.memory` no larger than declared |

- Wardyn creates both ConfigMaps in the governed namespace when the run is dispatched, before the pod exists. The pod reads them when its containers start, which is after release.
- Wardyn never mutates the pod, so the platform mounts the CA and sets the proxy variables itself, through these two ConfigMaps.
- A run with a disk limit needs an `ephemeral-storage` limit on every container, and the sum may not exceed it.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: app-7f9c
  namespace: team-a
  labels:
    wardyn.managed: "true"
    wardyn.component: adopted
    wardyn.run-id: 3b1f6c2e-5d4a-4f0e-9a77-0c2d8e1b6a10
  annotations:
    wardyn.dev/run-ticket: <the ticket from the 201>
spec:
  schedulingGates:
    - name: wardyn.dev/adopt
  runtimeClassName: gvisor        # only when pod_requirements names one
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: app
      image: registry.example.com/team/app@sha256:<64 hex>
      envFrom:
        - configMapRef:
            name: wardyn-run-3b1f6c2e-5d4a-4f0e-9a77-0c2d8e1b6a10-env
            optional: false
      volumeMounts:
        - name: wardyn-ca
          mountPath: /etc/wardyn-ca
          readOnly: true
      resources:
        limits:
          cpu: 500m
          memory: 512Mi
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
  volumes:
    - name: wardyn-ca
      configMap:
        name: wardyn-run-3b1f6c2e-5d4a-4f0e-9a77-0c2d8e1b6a10-ca
        optional: true
```

## What Wardyn checks

Four admission policies hold every pod and NetworkPolicy change in the namespace, with `failurePolicy` Fail. They are in [`pod-adoption-policy.yaml`](../../deploy/helm/wardyn/templates/pod-adoption-policy.yaml).

| Policy | What it refuses |
|---|---|
| Pod create | A pod without the gate, the three labels (the run id a UUID), a non-empty ticket annotation, or with a node named. One exemption: wardynd's own ServiceAccount creating the namespace canary |
| Gate removal | Removing the gate by anyone but wardynd; by wardynd while it also changes labels, annotations, owners, images, tolerations, node selection, affinity or the deadline, drops another gate, or adds an ephemeral container |
| Released pod | After release, any change to the labels, to an annotation under `wardyn.dev/`, to a network attachment annotation, or to a container or init container image. An ephemeral container or a resize is refused for every pod in the namespace |
| NetworkPolicy | Creating, changing or deleting a NetworkPolicy, or a Cilium or Calico namespaced policy, by anyone but wardynd. The one exception is a delete while the namespace is terminating |

Wardynd reads the policies and the namespace every 30 seconds, and the namespace is ready only while all of these hold:

1. The namespace enforces Pod Security restricted at the latest version.
2. Wardynd's default-deny NetworkPolicy is there with no rules, and every other NetworkPolicy in the namespace is a run's own, exactly as Wardyn wrote it. A Cilium or Calico namespaced policy, where the API server serves the kind, fails this.
3. Every pod is an adopted pod or the canary.
4. All four policies and bindings exist, fail closed, take no parameters, narrow nothing by selector, exclude nothing, match equivalent versions, deny rather than warn, and select this namespace.
5. A dry-run create of an ungated pod is refused with the create policy's own message.
6. The egress canary last proved NetworkPolicy enforced in the namespace, within twice its 10-minute interval.

When a pod appears, Wardyn checks it as a pod, from the pod's own fields:

| Area | What must hold |
|---|---|
| Identity | Not being deleted; the three labels match the run; the ticket annotation hashes to the run's; no annotation under `k8s.v1.cni.cncf.io/` or `v1.multus-cni.io/` |
| Still held | The gate is present, no node, phase Pending, not scheduled, and no container started |
| Pod | The RuntimeClass is the one resolved for the run's class; no host network, PID or IPC; the service account token not mounted; no sysctls; no Windows host process; no resource claims; no ephemeral containers |
| Volumes | Only `emptyDir`, ConfigMap, downward API, PersistentVolumeClaim, generic ephemeral, and projected from ConfigMap or downward API. A Secret, host path or service account token volume is refused |
| Containers | Every container and init container is a declared name, once, and every declared name is present. Each image is the declared one. CPU and memory limits are set and within the declared size. Only those and ephemeral storage are named |
| Disk | When the run has a disk limit, every container sets an ephemeral-storage limit and their sum fits it |
| Container security | No host port; no Secret through `env` or `envFrom`; a security context that is not privileged, forbids privilege escalation, adds no capability and keeps the default `procMount` |

- More than one pod that carries the run's ticket fails the run, and Wardyn starts none of them. A pod with the run's label and a wrong ticket is ignored: it stays gated, and teardown deletes it.
- At release, Wardyn reads the namespace's readiness, the run's own NetworkPolicy and the pod again, then patches only the gate. The patch tests the pod's UID, its resourceVersion and its gate list, so a changed or replaced pod stays held.
- A pod refused for any of this stays gated and never runs. The run fails, and teardown deletes the pod. If the pod left Wardyn's hold before release, the failure says its containers may have run.
- The pod's Pod Security checks (seccomp, running as non-root, dropped capabilities) are the API server's, not Wardyn's. The verifier checks only what the restricted level would not stop.

## Which routes an adopted run keeps

- The run ends when the pod ends, and its exit code is the pod's. A kill and a failed start reach the same teardown.
- Teardown deletes the run's pods and waits until they are gone, then the run's ConfigMaps, then its NetworkPolicy. The policy is never removed while a pod of the run may exist, since a pod no policy selects can send anywhere.
- Pause, resume, move, revive, exec, computer-folder bring-back and `PATCH` egress answer `422` `request_field_unavailable` for these runs. The audit action is `run.pod_adoption`: see [AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md).

## What Wardyn does not do

- It does not stop, see or record what happens inside the pod once it runs. Anyone with `pods/exec`, `pods/attach` or `pods/portforward` in the namespace acts inside the released pod. Its egress stays proxy-only, but Wardyn does not see or record those sessions.
- It does no session recording. An organisation that requires it cannot use adopted pods, and a run whose policy or default recording level is above `off` is refused.
- The pod's own DNS lookups are denied. Clients must use the proxy variables, so a client that resolves names itself fails.
- While wardynd is down, or its readiness says not ready, no new pod in the namespace can start, because the create policy still demands the gate. Running pods keep running. This is a stated property, not a fault.
- A failed or indeterminate canary takes the namespace out of service for up to 10 minutes, until the next canary.
- It does not audit data on a PersistentVolumeClaim, a generic ephemeral volume or a ConfigMap the pod mounts.
- It cannot see an API server PodSecurity exemption, by user, RuntimeClass or namespace. The verifier's own checks still apply.
- The policies hold only as far as the configured identities are right. A cluster administrator can edit or delete them. Readiness re-reads them every 30 seconds, so a deletion takes the namespace out of service within that window. It does not read the policies' expressions or their `matchConditions`: an operator who adds narrowing `matchConditions` narrows enforcement.
- Cluster-wide allow policies are not checked by readiness or by the NetworkPolicy policy: a CiliumClusterwideNetworkPolicy, a Calico GlobalNetworkPolicy, or an AdminNetworkPolicy with `Allow`, which is evaluated before NetworkPolicy. Do not grant such allows to a governed namespace.
- A network annotation of a CNI other than Multus, one that adds an interface, is unknown to the verifier.
- Deleting the governed namespace drops the run's NetworkPolicy at once, since the policy allows that delete while the namespace terminates. A released pod then keeps running outside the proxy until its own `terminationGracePeriodSeconds` ends, which the verifier does not bound.
- Node placement is the platform's choice, within the run's RuntimeClass. The egress canary in the namespace runs on one node, as the runs-namespace canary does.
- One run binds one pod. A Deployment that recreates its pod gets a new pod that stays gated forever.
- Who may name a governed namespace is not decided per person: any principal that may create runs can name one the server lists as ready.
- A run takes no credential grant: a policy that resolves with one is refused at create. Wardyn puts no credential where it cannot see.

The threat model states the boundary and these residuals: [B13b](../../threatmodel/THREAT-MODEL.md#b13b--platform-created-pod-vs-run).

## Not supported

- Self-hosted and organisation runners. The setting is for wardynd's own cluster, and `wardyn-runnerd` refuses it. A pool with both places an adopted run on wardynd's own cluster; a pool with only runners refuses it.
- Waiting in a pool's queue. A pool that caps its runs at once, or has no room for the run now, refuses it, since only the create's answer carries the ticket.
- More than one pod per run. The ticket holds one pod.
- Organisations that require session recording, and runs whose policy sets a recording level above `off`.
- An `Idempotency-Key` on the create.
- Any request field a run Wardyn does not create cannot carry. These are an agent, a task, a command, a repository, a drive, a start folder, `containers` of its own, a machine kind, a GPU, a schedule, a placement and a credential grant. Each answer is in [Adopted pods](../sdk.md#adopted-pods).
- A Kubernetes older than 1.30, a namespace that does not enforce Pod Security restricted, and a CNI that does not enforce NetworkPolicy.
- A pod that carries a Secret, a host path, a service account token, a secondary network or a device claim.
