> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Kubernetes: the agent-sandbox backend

- An optional way to make each run's agent pod: a [kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) controller creates it from a `Sandbox` object, not Wardyn directly.
- Off by default. Server mode only. Keep and the platform template are still experimental.
- Turning it on trusts that controller with every run's pod. Read [what it widens](#what-turning-it-on-widens) first.

## What is claimed

- Off by default. Tested in CI on kind, Kubernetes v1.30.0 (kind v0.23.0, node image pinned by digest), Calico, with agent-sandbox v1.0.9 by digest, whose API is `v1beta1` (beta). Server mode only.
- The CI job `conformance-k8s-agent-sandbox` runs twice, at CC1 (runc) and at CC2 (gVisor, a RuntimeClass whose handler is `runsc`), on train pull requests, pull requests into a release branch, and pushes to main only. It is not a required check. Its cluster is its own: this page says nothing about the Kubernetes version of Wardyn's plain `conformance-k8s` job.
- CC3 is qualified under Kata 3.32 (`kata-qemu`) by the sandbox qualification, `scripts/kind-agent-sandbox-qual.sh` (the `sandbox_qual` run of `lane-check.yml`). It is run by hand, not on pull requests. It runs the same suite and the move cases on a tainted isolated node whose RuntimeClass handler is `kata-qemu`, plus `TestConformanceK8sKata`. Two Kata limits hold (see [Kata (CC3)](#kata-cc3)).
- The job checks:
  - the plain conformance suite plus the backend's own cases, with the backend on. The job fails unless each backend case it names passes, the keep and warm-pool cases among them;
  - every decision of the two admission policies, on a real API server;
  - each verb in the chart's Role, with `kubectl auth can-i` under a separate account;
  - at CC2, from inside the agent pod: gVisor's own boot log, and a kernel release that is not the node's;
  - for every run the suite makes, the class it asked for and its pod's RuntimeClass, read back from the API server. `TestProxyHopTLSK8s` asks for CC1 on purpose and runs at CC1 on both legs;
  - moving a kept run: export, import, writes only beneath the carried folders, and no network until revive.
- The suite itself runs as the wardynd ServiceAccount, which is bound to cluster-admin. So the chart's Role is not proven end to end.
- Not tested:
  - a controller rewriting a pod for real (fake clients only);
  - any other controller version.

## How a run is made

1. Wardyn creates the drives, the two NetworkPolicies, the Secret and the proxy pod, in the same order as without this backend.
2. It builds the agent pod as usual, then creates a bare `Sandbox` with the pod's name. The template carries a scheduling gate, `wardyn.dev/verify`, so no container can start yet.
3. It waits for the controller's pod and reads it back. Any difference from the pod Wardyn asked for, or a gate that is already gone, refuses the run and deletes the Sandbox.
4. Only then does it remove the gate, with a patch pinned to the pod's UID and resourceVersion. If the pod changed meanwhile (the scheduler's own status write moves its resourceVersion), Wardyn reads it again, repeats the whole check, and tries again, up to 3 patches in all.
5. The rest is unchanged: exec, terminal, logs, recording, drives, and the per-run NetworkPolicies, which stay the only policies that select the pod.

## Install the controller

- Wardyn's chart never installs the controller or its CRD. You do, and only the core install.
- Do not install the extensions manifest. Its ClusterRole adds NetworkPolicy write rights cluster-wide, and Wardyn does not use its claims or warm pools. A [platform template](#a-platform-template) needs only one CRD from it, not its controller.

1. Download `sandbox.yaml` from the agent-sandbox `v1.0.9` release.
2. Check its sha256 against the one that release publishes.
3. Replace the controller image tag with the digest: `registry.k8s.io/agent-sandbox/agent-sandbox-controller@sha256:ef1a1a3076afc996e711c44b388fbb7ffb7cd6858953d7e685166b299d77bd38`.
4. Apply it and wait for the controller to roll out.

- Which releases are supported, and what boot checks: [Supported versions](#supported-versions).

## Supported versions

| Part | Supported |
| --- | --- |
| agent-sandbox release | `v1.0.9` only. It is the minimum and the only supported release. Earlier and later releases are not supported; see [Coming from another release](#coming-from-another-release). |
| API Wardyn uses | `agents.x-k8s.io/v1beta1` `sandboxes`, and with a [platform template](#a-platform-template) `extensions.agents.x-k8s.io/v1beta1` `sandboxtemplates`. Both are beta. |
| Kubernetes | `v1.30` or later; tested on `v1.30.0`. |

- Support is listed by release, never as a range: this beta API has changed in patch releases.
- A release is added only after Wardyn's CI has run this backend's suite against it, in a Wardyn release whose notes name it.
- A new API version, such as `v1`, is taken up in a Wardyn minor release. Its notes name the controller releases it supports.

### Which release a cluster runs

Wardyn cannot read this at boot (see the note below). An administrator can:

```
kubectl -n agent-sandbox-system get deployment agent-sandbox-controller -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl get crd sandboxes.agents.x-k8s.io -o jsonpath='{.spec.versions[*].name} {.status.storedVersions}{"\n"}'
```

- The image should be agent-sandbox `v1.0.9`, by tag or by the digest in [Install the controller](#install-the-controller).
- The CRD should list `v1beta1` only, in both places.

### Coming from another release

| The cluster runs | What Wardyn does | What to do |
| --- | --- | --- |
| `v0.4.x` or earlier (`v1alpha1` only) | Boot refuses and names the versions served. | Follow upstream's path: `v0.5.2` or later, the v0.5 storage migration, then `v1.0.9`. |
| `v0.5.x` (`v1beta1` and the deprecated `v1alpha1`) | Boot warns. Runs are expected to fail at create: Wardyn sets `spec.failedPodPolicy`, which these releases' Sandbox schema does not have, and it creates with strict field validation. Nothing starts. | Finish the v0.5 storage migration, check that every agent-sandbox CRD lists only `v1beta1` in `status.storedVersions`, then upgrade to `v1.0.9`. |
| `v0.6.x` to `v0.9.x` | Upstream published no release with these numbers: it went from `v0.5.6` to `v1.0.0`. A controller that reports one is not an upstream release, so Wardyn cannot know what it serves. What it does follows what the cluster serves: see [When the API changes](#when-the-api-changes). Not tested. | Run the two commands in [Which release a cluster runs](#which-release-a-cluster-runs). If `v1alpha1` is listed or stored, follow the `v0.5.x` row. If only `v1beta1` is listed, upgrade the controller to `v1.0.9`. Ask whoever built the controller which upstream release it comes from. |
| `v1.0.0` to `v1.0.7` | Boot passes. Runs are expected to fail at create, as above. | Upgrade to `v1.0.9`. Within `v1.0.x` there is no API migration. |
| `v1.0.8`, or `v1.0.10` and later | Not tested. `v1.0.14` adds a pod label, `agents.x-k8s.io/sandbox-uid`, that the start check does not allow, so runs are expected to be refused at start. | Run `v1.0.9`. |

- Upstream's upgrade procedure, including the storage migration and the webhook cleanup after `v1.0.0`: [API migration guide](https://github.com/kubernetes-sigs/agent-sandbox/blob/main/docs/api-migration-guide.md) and the [v1.0.0 release notes](https://github.com/kubernetes-sigs/agent-sandbox/releases/tag/v1.0.0). Wardyn has not run this upgrade itself.
- The upgrade changes the controller for every tenant of the cluster. Upgrade it first, check it, and only then turn the backend on.

### Sharing a controller the cluster already runs

- Wardyn can use an existing `v1.0.9` controller. Set `k8s.agentSandbox.controller.namespace` and `k8s.agentSandbox.controller.serviceAccount` to the identity it runs as. The admission policy holds the pods that identity creates in a runs namespace to the gate, a Sandbox owner and no node at create. With a wrong identity it holds nothing, and only Wardyn's start check remains.
- If that controller also runs the extensions (claims and warm pools), its ClusterRole writes NetworkPolicies cluster-wide. Turning the backend on trusts that controller with every run's pod. Read [what it widens](#what-turning-it-on-widens).

### What Wardyn relies on

| Part | What Wardyn writes or reads |
| --- | --- |
| `Sandbox` spec | Writes `spec.podTemplate` (labels, annotations, pod spec), `spec.service: false` and `spec.failedPodPolicy: Retain`. Reads the template back at keep and revive. |
| `Sandbox` metadata | Reads `uid`, `generation` and `deletionTimestamp`, and the pod's controlling owner. |
| `Sandbox` status | Reads the `Ready` condition. `False` with reason `InvalidConfiguration` is the controller saying it could not make the pod. |
| The controller | Makes one pod named for the `Sandbox`, owned by it, from its template. Makes it again when it is deleted. |

### When the API changes

| Change | What Wardyn does |
| --- | --- |
| The cluster does not serve `agents.x-k8s.io/v1beta1` | Boot refuses and names the versions of that group the cluster serves, or `no version`. |
| `agents.x-k8s.io/v1beta1` is served, but its resources cannot be read or include no `sandboxes` | Boot refuses and names the missing resource. |
| `agents.x-k8s.io` also serves, or prefers, another version | Boot logs a warning naming the served and preferred versions, and goes on. A controller release that serves it is not supported. |
| A platform template is set | Boot checks `extensions.agents.x-k8s.io` the same three ways, for `sandboxtemplates`. Without a template it never reads that group, so another version there raises nothing. |
| The served schema does not know a field Wardyn writes | The `Sandbox` create is refused with the field's name, and the agent pod never starts. The run's proxy pod and other objects made before it are rolled back. The field is never dropped. |
| The controller makes a pod other than the one asked for | The run refuses at start: [What the read-back proves](#what-the-read-back-proves). |
| The controller reports a refused pod under another `Ready` reason | The run still refuses when no pod appears within `30s`, but without the controller's own words. |

> [!IMPORTANT]
> Boot cannot see which controller release runs. The CRDs carry no release label, and the controller's Deployment is in a namespace Wardyn holds no rights in. Another release that serves the same `v1beta1` schema boots with no warning. The table above is what is supported, not the boot check.

## Kata (CC3)

- A Kata node must set `disable_guest_empty_dir = true` in the `[runtime]` section of its Kata configuration. By default, Kata 3.32 makes each disk-backed emptyDir inside the VM's own storage, outside the kubelet's volume directory. The kubelet then never measures it, so `disk_mib` (an emptyDir size limit the kubelet enforces by eviction) is not enforced.
- An exec that writes to stdin and then closes it loses the output that follows the close. Kata 3.32's shim keeps one closed flag for an exec's stdin, stdout and stderr, so every read after a stdin close fails. Wardyn's own execs that send no input (the run's file list, resource and service checks, sign-in reads and the like) start with no stdin at all, so they keep all their output. Under Kata, a process in such an exec that reads stdin waits until the exec is cut, where elsewhere it reads end of file.

## Still experimental

- Keep and the platform template are separate switches, and each stays experimental:
  - keep, until its signed-in walk runs green every night and gates releases;
  - the platform template, until CI installs its CRD and runs its cases on a real API server.

## Turn it on

| Setting | Value | Meaning |
| --- | --- | --- |
| `k8s.agentSandbox.enabled` | `false` by default | The switch (`WARDYN_K8S_AGENT_SANDBOX`). Needs `k8s.enabled=true` and an enforced NetworkPolicy. |
| `k8s.agentSandbox.controller.namespace` | `agent-sandbox-system` | The namespace the controller runs in. |
| `k8s.agentSandbox.controller.serviceAccount` | `agent-sandbox-controller` | The ServiceAccount it runs as. Change both values if you installed it elsewhere. |
| `k8s.agentSandbox.template` | empty by default | Experimental. A `SandboxTemplate` in the runs namespace whose `sandbox-template.wardyn.dev/` annotations the agent pod takes (`WARDYN_K8S_AGENT_SANDBOX_TEMPLATE`). See [A platform template](#a-platform-template). Needs `enabled=true`. |

- The chart refuses `k8s.allowUnenforcedNetPol`, `k8s.ackAmbientDefaultDeny`, and a controller identity equal to wardynd's own ServiceAccount.
- Needs Kubernetes 1.30 or later. Scheduling readiness and ValidatingAdmissionPolicy are both stable since v1.30 ([pod scheduling readiness](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-scheduling-readiness/), [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/), read 2026-11-03).
- Tested on Kubernetes v1.30.0 only. Wardyn's start check knows the pod fields a v1.30 API server fills in. On a later minor, a field or default the check does not allow can make the runs it touches refuse at start. The pod stays held, so nothing runs, and the refusal names the field.
- Off renders what the chart rendered before the key existed: no extra RBAC, policy, CRD or env.
- On adds `patch` on `pods` and `create`, `get`, `list`, `delete` on `sandboxes` to wardynd's Role in the runs namespace, and two admission policies. Nothing goes in a ClusterRole.
- At boot wardynd also asks the API server whether it holds each of those verbs, and refuses to boot if one is missing.

## A platform template

- A platform team can own an agent-sandbox `SandboxTemplate` that Wardyn reads for the agent pod. Experimental, off by default.
- What this delivers: templates, contributing annotations under `sandbox-template.wardyn.dev/` only. Wardyn's own warm pools and claim stand in for the upstream ones (below). Placement comes only from Wardyn's own settings, and a template's own placement fields are refused. Wardyn still builds the whole agent pod: its containers, env, Secret references, security context, resources, volumes, DNS, `hostAliases`, deadline, gate, labels, ServiceAccount settings, placement and runtime.

### Install the template's CRD only

1. Download `extensions.yaml` from the agent-sandbox `v1.0.9` release. Its sha256 is `02e8ff6942ea74f61418ee71e42aee8803232ddae3c000f2197ce14969fcbf6a` (read 2026-11-10 from the release).
2. Apply only its `CustomResourceDefinition` named `sandboxtemplates.extensions.agents.x-k8s.io`. Leave out its Deployment, ClusterRole, ClusterRoleBinding and the claim and warm-pool CRDs.
3. Create the template in the runs namespace, and set `k8s.agentSandbox.template` to its name.

- The CRD requires `spec.podTemplate.spec.containers`. Set it to `[]`: a container in the template is refused.
- The chart adds `get` on that one `sandboxtemplates` name to wardynd's Role. Nothing else.
- Boot reads the template in every runs namespace, and refuses to boot if it is missing, unreadable or refused. Each run reads it again before its `Sandbox` is created, so a later edit is checked too.

### What Wardyn takes from it

| Template field | How it is used |
| --- | --- |
| `metadata.annotations` under `sandbox-template.wardyn.dev/` | Added. A key Wardyn already set must have the same value. |

- Placement and runtime come only from Wardyn's own settings: `k8s.sandbox.*` (`WARDYN_K8S_SANDBOX_PLACEMENT`) and the confinement class's RuntimeClass. The boot canary proves NetworkPolicy enforcement on that placement, so a template could move agent pods to nodes it did not check.
- So template placement is refused until the canary covers it: `nodeName`, `nodeSelector`, `affinity`, `tolerations`, `topologySpreadConstraints`, `priorityClassName`, `schedulerName` and `runtimeClassName`. The template does not supply a confinement class.
- Anything else the template sets refuses the run before any `Sandbox` is created too. That includes containers, init and ephemeral containers, volumes, security contexts, `serviceAccountName`, token automount, host namespaces, `hostUsers`, `shareProcessNamespace`, DNS fields, `hostAliases`, `restartPolicy`, lifetime fields, `schedulingGates` and `resources`.
- Pod labels are refused: a label can match a NetworkPolicy that allows the pod more egress.
- The template's own fields (`networkPolicy`, `service`, `volumeClaimTemplates`, and the four policy fields away from their defaults) are refused too. They are read only by the extensions controller, which is not installed.
- An empty value (`""`, `[]`, `{}`) sets nothing and is accepted. `false` and `0` are settings, and are refused.
- Tested with fake clients only. CI installs no `SandboxTemplate` CRD.

### Claims and warm pools

- Wardyn has its own warm pools and claim: idle placeholders that hold room on a node, and a run that removes one and prefers its node. See [Kubernetes: warm pools](kubernetes-warm-pools.md).
- A warmed pod is never handed to a run while the start check needs a held pod. The upstream `SandboxWarmPool` and `SandboxClaim` are not used, and neither are Wardyn's own placeholders handed over: a run only prefers the placeholder's node. A pod from an upstream warm pool cannot meet the gate claim, for these reasons:
  - its per-run parts are missing: env and Secret references, managed files, the proxy address and the run labels its NetworkPolicies select;
  - most of a pod's spec cannot change after create, so a claim cannot add them later;
  - it is already running when claimed, and the read-back checks a held pod;
  - the v1.0.9 `SandboxClaim` carries no scheduling gate, Secret reference or `hostAliases`;
  - its controller's ClusterRole adds NetworkPolicy write rights in every namespace.
- The project has measured no time saving from a warm pool. `wardyn_run_start_warm_seconds` ([Monitoring](monitoring.md)) times a run's create and whole start by whether it claimed a Ready placeholder, so a deployment with pools can measure its own: see [what it saves](kubernetes-warm-pools.md#what-it-saves-and-when-it-does-not).

## What turning it on widens

| # | Widening | Size | What to do |
| --- | --- | --- | --- |
| 1 | The controller becomes a trusted actor. Its ClusterRole can create, delete, patch and watch pods, services and PVCs in every namespace. | It can create any pod, with any ServiceAccount. Pod Security Admission still applies. | Trust it, or leave this off. Install the core controller only. |
| 2 | wardynd gains `patch` on `pods` in the runs namespace, to remove the gate. | Small. wardynd already creates and deletes pods and NetworkPolicies there. | The patch carries the pod's UID and resourceVersion. |
| 3 | A second way to take a pod out of its NetworkPolicy: edit the Sandbox's template labels. The controller copies label edits onto the live pod. | The same power as `patch` on pods, but a different verb on a different resource. An existing RBAC review may not cover it. | Nobody else may write `sandboxes` in the runs namespace. Keep the admission policies on. |
| 4 | wardynd holds `create`, `get`, `delete` on `services` and `create`, `get`, `update`, `deletecollection` on `endpointslices.discovery.k8s.io` in the runs namespace on every Kubernetes install with `k8s.runService.enabled` (the default), because every run then reaches its proxy through its own Service. It holds them too with `k8s.mcpOwnSandbox.enabled`, because each MCP server in its own sandbox gets Services of its own. | The chart's two admission policies hold creates, updates and deletes to a run's own selector-less ClusterIP Service, named for the run, and its EndpointSlices. | Keep the admission policies on. Keep other Services out of the runs namespace. |

- Widening 1 in plain words: a pod that runs outside any NetworkPolicy is not confined. The controller can make one.
- Wardyn's own verbs on Sandboxes are create, get, list and delete. It holds no update, patch, watch or deletecollection on them.
- A Sandbox holds what the pod holds: Secret references, no values. Anyone who can read `sandboxes` sees what a reader of `pods` sees.
- A Sandbox that is not Wardyn's but has its name or labels is not trusted: the create fails on a name collision, and the read-back checks the pod's owner.

## The admission policies

- With the switch on, the chart renders two `ValidatingAdmissionPolicy` objects with bindings for the runs namespace. Both fail closed.
- The gate policy selects pod creates by the controller's authenticated identity, which no admission hook can rewrite. It refuses a pod without the gate, without a `Sandbox` owner, or that names a node.
- The ungate policy selects an update of a pod that held the gate. Only wardynd's ServiceAccount may remove it, and not in the same write as a change to labels, annotations, owners, images, tolerations, node selector, affinity, the deadline or the node, or an added ephemeral container.
- What they do not cover:
  - they are right only while the two configured identities are right (the controller's and wardynd's);
  - they say nothing about a hook that is not subject to admission, such as a compromised API server;
  - they do not stop someone who can write `sandboxes` from editing a label, which is why widening 3 is a rule for your RBAC too.
- A create the policy refuses is retried by the controller. You see repeated `SandboxPodCreateFailed` events on the `Sandbox`, and the run ends with the controller's words.

## The gate claim

- The gate holds unless the controller or an admission hook removes it. The two policies now cover the create and the gate-removal hooks, as far as the two identities are right.
- If a pod is read back without the gate, Wardyn refuses, tears the run down and says the pod may have started. It never says "nothing ran" in that case.
- The NetworkPolicy exists before the pod is created, whatever happens to the gate.
- What CI shows is API order and first-exec behaviour, the same as the plain path. It is not a proof about how fast your CNI programs a policy.

## What the read-back proves

| It proves | It does not prove |
| --- | --- |
| At start, the pod the controller made matches what Wardyn asked for: containers, images, env, mounts, security context, resources, volumes, `hostAliases`, DNS, RuntimeClass, placement and the labels the NetworkPolicy selects. No extra container or volume. | Anything after the gate is removed. |
| The pod is still held when it is checked: gate present, no node, phase Pending. | That nothing edited a Sandbox or pod later. |

- Afterwards, Wardyn reads Status. Each of these ends the run at the next Status read:
  - the pod carries a gate again;
  - a label the NetworkPolicies select is missing or changed;
  - a container or init container runs a different image than the Sandbox template asked for;
  - the Sandbox's spec was edited after create (its generation is above 1);
  - the Sandbox was replaced by one with a different identity (the pod's controlling owner UID is not the Sandbox's), such as one deleted with the orphan policy and made again under the same name;
  - the Sandbox is being deleted, or is missing while the pod lives.
- Nothing watches between reads, so this is not a time bound.
- The run ends as failed, and the replaced-pod sentence below is recorded as the run's failure hint.
- Teardown finds the run's agent pod by its fixed name, not by a label, so a pod whose labels were edited is still deleted.
- A mutating webhook that injects a sidecar makes the read-back refuse the run, though the plain path accepts it. That is deliberate.
- A cluster-wide default PriorityClass (`globalDefault: true`) makes runs refuse at start when placement leaves `priorityClassName` unset, naming `spec.priorityClassName`, though the plain path accepts it. Name a class in the placement's `priorityClassName` (`WARDYN_K8S_SANDBOX_PLACEMENT`), so the read-back expects it.

## What the person sees

| When | Sentence |
| --- | --- |
| The cluster changed the pod | k8s: agent sandbox: this run did not start: the cluster changed the pod Wardyn asked for (`<field>`). Nothing ran. Ask your administrator |
| The pod was replaced after start | This run ended: its pod was replaced outside Wardyn, and Wardyn does not start a replacement. Files on your drives are kept. Start a new run. |
| At boot, a placement label key (podLabels) in the controller's group (`agents.x-k8s.io/`) | k8s: WARDYN_K8S_SANDBOX_PLACEMENT: podLabels key "`<key>`" is refused: kubernetes.io/ and k8s.io/ keys can loosen confinement (only cluster-autoscaler.kubernetes.io/safe-to-evict is allowed) |
| `linux_vm` | k8s: a "linux_vm" sandbox runs only on a registered runner that offers it |
| Under `wardyn-runnerd`, at boot | k8s: the agent-sandbox backend does not run under wardyn-runnerd; unset WARDYN_K8S_AGENT_SANDBOX |
| The template sets a pod field | k8s: agent sandbox: SandboxTemplate `<namespace>`/`<name>`: spec.podTemplate.spec.`<field>` is refused: Wardyn builds the whole agent pod and takes its placement and runtime only from its own settings, where the boot canary proves NetworkPolicy enforcement; a template sets only annotations under sandbox-template.wardyn.dev/ |

## Keep and revive

- Experimental, off by default: `k8s.agentSandbox.keep.enabled` (`WARDYN_K8S_AGENT_SANDBOX_KEEP`). Needs the backend on, and the per-run Service on (`k8s.runService.enabled`, `WARDYN_K8S_RUN_SERVICE`) with the Role's verbs on `services` and `endpointslices`. The chart grants them with the Service; a Role you write yourself must grant them.
- Kubernetes has no pause button. A run is kept only when its time runs out. Extend it, then revive it from its page.

| Step | What happens |
| --- | --- |
| A run that can be kept starts | It is interactive, with its work folder on a kept drive. Every run gets a Service with no selector and an EndpointSlice that points at its proxy pod, and its agent reaches the proxy at the Service's address; a run that can be kept also has its agent owned by that Service. |
| Its time runs out | If its agent is `claude-code` or `codex-cli`, Wardyn stops the proxy, then deletes the agent pod. The controller makes it again behind the gate, with no node and no compute. The work folder and the run's Secret stay. A run of any other agent ends as with keep off, and its `run.ended` audit row says why. |
| Extend, then revive | A new proxy pod with a fresh run token and the current limits, then the same check before start on the held pod, then the gate comes off. The task is not run again. |
| Restart with current limits, on a live run that can be kept | A new proxy pod. The agent keeps running and reaches it at the same address. |
| Any other run | Built as with keep off. Its end stops it, and revive answers 409 `revive_unsupported`. A run lost in an outage is kept and can be revived, as with keep off: [Kubernetes keep](run-lifetime.md#kubernetes-keep-revive-restart-and-pause). |

- Lost at keep: running programs, memory, open connections and the agent's conversation, which lives in the home folder. The work folder stays.
- After a revive the conversation does not continue. Start the agent again from the terminal.
- A revived pod's deadline counts again from its new start.
- A kept run's held pod still counts against a ResourceQuota in the runs namespace.
- A kept run keeps its Secret for the whole grace: secret env, managed files and its first proxy config, with the old run token and the run's CA key. Revive revokes that token. Docker keeps the config only sealed in the database.
- Keep leaves a marker file in the kept work folder, `.wardyn/booted-<run id>`. If it is deleted, the next revive starts the agent as on a first boot.
- The agent of a run that can be kept no longer goes with its proxy pod. Deleting that proxy pod by hand leaves the agent running with no network: its NetworkPolicy allows only its own proxy pod.
- Revive checks the held pod against its `Sandbox`'s stored template. It refuses a `Sandbox` whose spec was edited, and one deleted and made again under the same name: Wardyn records the UID of the `Sandbox` it made on the run's EndpointSlice and checks it at each end, status read and revive. Anyone who can both create `sandboxes` and write `endpointslices` in the runs namespace can defeat that record, so keep those rights to wardynd.
- The pool's keep chip and the ending-soon notice say files are kept on every interactive run of such an install. Only runs with a kept work folder and a `claude-code` or `codex-cli` agent are kept.
- An EndpointSlice pointed anywhere else does not reach the agent. Its NetworkPolicy allows only its own proxy pod, matched after Service translation; Wardyn's conformance suite checks this on Calico.
- A run's agent pod starts moments after its NetworkPolicy is made. That the policy holds from the pod's first packet is the CNI's property: an opt-in conformance check (`WARDYN_TEST_K8S_FIRST_PACKET=1`) measured it on Calico; check it on any other CNI before relying on it.
- Pause in place, which freezes a running run with its memory, is Docker-only. Kubernetes has no safe way to freeze a pod without a privileged program on every node.

## Switching it off with live runs

- Switching off does not stop existing pods. A run that already started keeps running, because Wardyn removed its gate. Off also removes the RBAC on Sandboxes, so Wardyn can no longer delete them.
1. Drain first: let runs end or stop them.
2. Confirm their Sandboxes are gone: `kubectl get sandboxes -l wardyn.managed=true` in the runs namespace.
3. Or delete the survivors: `kubectl delete sandboxes -l wardyn.managed=true`.

- A Sandbox left behind keeps the controller watching it. If its pod is ever replaced, the controller makes the replacement from the template, which carries the gate, so it stays held and never starts.
- Switching off also removes the backend's two pod admission policies with the chart. After that, a replacement stays held only because the controller copies the template; no policy checks it.
- The per-run Service and EndpointSlice policies stay: they render with `k8s.enabled` and either `k8s.runService.enabled` or MCP own-sandbox on (`k8s.mcpOwnSandbox.enabled`, or a `WARDYN_MCP_OWN_SANDBOX` env or extraEnv entry), unless `k8s.admissionPolicies.create` is false (unset, it follows `k8s.rbac.create`).

- Turning keep off tears kept runs down at the next lease pass, about a minute later. A run started with keep on that is still running keeps using its Service, and the Service owns its agent: deleting the Service ends that run. Teardown deletes each run's Service whether keep is on or off.
- After a rollback to an earlier release with keep off, a run started on this release leaves its Service and EndpointSlice when it ends. Once that run has ended, delete them with `kubectl delete services,endpointslices -l wardyn.run-id=<run id>` in the runs namespace. Never delete a live run's Service: its agent reaches its proxy only through it, and a kept run's agent is owned by it.

- Stop and kill delete the Sandbox before the pods, so the controller does not recreate the agent pod. A failed Sandbox delete returns an error and keeps the NetworkPolicies. The orphan sweep also lists Sandboxes.

## Not supported

| Not supported | What happens |
| --- | --- |
| Runner mode (`wardyn-runnerd`) | Refused at boot. |
| The upstream claims and warm pools | Not used. Wardyn's own are in [Kubernetes: warm pools](kubernetes-warm-pools.md); see [Claims and warm pools](#claims-and-warm-pools). |
| Template fields outside the list | Refused before the `Sandbox` is created. See [A platform template](#a-platform-template). |
| Pause in place | Never offered. Wardyn never suspends a Sandbox. With keep on, a run is kept at its end and revived instead: [Keep and revive](#keep-and-revive). |
| `linux_vm` | Refused as before. |
| Revive, restart with current limits | With keep on, for a run that can be kept: [Keep and revive](#keep-and-revive). A run lost in an outage and kept: [Kubernetes keep](run-lifetime.md#kubernetes-keep-revive-restart-and-pause). Otherwise 409 `revive_unsupported`, as on the plain path. |
| Controller versions other than v1.0.9 | Unsupported: [Supported versions](#supported-versions). |

- Other limits of the Kubernetes substrate are in [Kubernetes: known gaps](kubernetes-known-gaps.md).
