> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Kubernetes: warm pools (experimental)

- A warm pool keeps idle placeholder pods on nodes that already hold a pool's agent image and have room for a run.
- A run that fits a pool removes one placeholder and prefers its node. Its own pods are still made fresh and checked before start.
- Off by default. Experimental. Server mode only. These are Wardyn's own placeholders, not the agent-sandbox `SandboxWarmPool`.

## Settings

| Setting | Env | Meaning |
| --- | --- | --- |
| `k8s.warmPools[].name` | `WARDYN_K8S_WARM_POOLS` (JSON) | The pool's name: a DNS label of at most 30 characters, unique. |
| `k8s.warmPools[].image` | the same JSON | The agent image. A run matches only the exact same string. |
| `k8s.warmPools[].class` | the same JSON | `CC1`, `CC2` or `CC3`. A `CC2` or `CC3` pool needs its RuntimeClass pinned. |
| `k8s.warmPools[].cpu` and `.memory` | the same JSON | The agent's room each placeholder holds. A run fits when its requests are at or below these. |
| `k8s.warmPools[].size` | the same JSON | Placeholders to keep: 0 to 20, at most 50 across all pools. |
| `k8s.warmPoolPriorityClass.create` | none | `true` by default: the chart renders a PriorityClass of value -10 that never preempts. |
| `k8s.warmPoolPriorityClass.name` | `WARDYN_K8S_WARM_PRIORITY_CLASS` | Defaults to `<namespace>-<fullname>-<hash>-warm-placeholder`. With `create=false`, name a class you made. |

- Boot refuses a malformed value, an unpinned `CC2` or `CC3` class, and any pool under `wardyn-runnerd`.

## What a placeholder holds

| It holds | It does not hold |
| --- | --- |
| One container running the pool's image idle. | Settings, secrets, files or drives. |
| The pool's `cpu` and `memory` plus a proxy's share, with requests equal to limits. | A service-account token, or any run's labels. |
| Priority -10 from the chart's class, so any run evicts it. | Any network allowance from Wardyn. Where the namespace enforces NetworkPolicy, Wardyn adds `wardyn-warm-deny`, a policy that allows no traffic for placeholders, and it stands before the first one is made. Other matching policies and the platform's network exceptions still apply. |

- A webhook in the runs namespace can change any pod. Wardyn checks each placeholder as the API server stored it, when its create returns and on every pass. It deletes one that holds anything, has more than one container, runs another image or shares a host namespace. When its own create returns, it also deletes one that lost its `wardyn.component` or `wardyn.warm-pool` label, which the deny-all policy and each pass find it by. That pool then waits 5 minutes. Such a placeholder can start before it is deleted. The deny-all policy covers it unless a webhook removed its `wardyn.component` label, or put it on the host network, where most network plugins apply no policy.
- Apart from the pod its own create just made, a warm pool deletes only pods it read with `wardyn.component=warm`, whatever their name, and treats each of them as a placeholder. A pass acts on the labels its list saw, so a listed pod whose label is removed after that list can still be deleted in the same pass.
- A pod that already holds a placeholder's name is judged as above only while it also carries that pool's `wardyn.warm-pool` label. Its delete names the version Wardyn read, so a pod relabelled in between is spared. Any other pod of that name is left alone by this check (one carrying `wardyn.component=warm` still falls under the rule above): the pool logs a warning that names the pod and waits 5 minutes. Each create takes the pool's lowest free number, so once the pool reaches that name it makes no more placeholders until the pod is deleted or recreated under another name.
- A placeholder whose `wardyn.component` label was removed after its create becomes such a pod once a pass's list no longer sees it. No later pass judges it, and it stays outside `wardyn-warm-deny`, which selects that label, until you delete it.
- Each pass reads `wardyn-warm-deny` by name. If it is not exactly the deny-all policy, the placeholders are deleted first, and none is made until the right policy stands.
- A policy named `wardyn-warm-deny` without both of Wardyn's labels, `wardyn.managed=true` and `wardyn.component=warm`, is another owner's, even when its rules are exactly the deny-all ones. Wardyn never deletes or changes it. The placeholders are still deleted, each pass logs a warning, and no placeholder is made while that policy holds the name.

## How a run claims one

1. The run's image is the same string as a pool's, its class is the pool's, and its cpu and memory requests fit. The first such pool in the list is used.
2. Wardyn removes one Ready placeholder of that pool. The delete names the placeholder's UID and version, so two runs never take the same one.
3. Wardyn waits up to 15 seconds for the placeholder to be gone, so its room is free.
4. The run's proxy and agent pods prefer that node. It is a preference: the placement's required rules still decide, and another node is used if the room is taken.
5. The pool makes a replacement at its next pass; passes run every 10 seconds.

- A run that fits no pool, or finds no Ready placeholder, starts as it would without pools.
- The pool's image needs a working `sh` and `sleep`. Without them the placeholder's container exits and restarts. It can briefly show Ready before it exits, so a run can still claim it. A placeholder created before 0.10.1 keeps its old command, which can spin and count as Ready, until it is replaced.

## What it saves, and when it does not

- Expected: the image download and the wait for room or a new node.
- CI times the create call of paired starts on one kind node: one that claims a placeholder and one that finds none. The line `warm pool start timing`, in the job summary of `conformance-k8s-agent-sandbox`, holds how many of five pairs completed, every sample and both medians. The image is on the node in both, so it shows no image download, from a slow registry or any other, and no wait for room or a new node.
- A warmed pod is never handed to a run while the start check needs a held pod, and a running placeholder is not held: see [Claims and warm pools](kubernetes-agent-sandbox.md#claims-and-warm-pools) for the reasons.
- `wardyn_run_start_warm_seconds{phase,warm_pool}` ([Monitoring](monitoring.md)) times the `create` and `total` of runs that reached RUNNING, by `warm_pool`: `claimed` (the run took a placeholder), `no_ready` (it fit a pool and found none to take) or `no_fit` (it fit no pool). Compare `claimed` with the other two to see what a claim saves. It counts only runs that reached RUNNING, so count the starts that failed separately. `wardyn_run_start_phase_seconds` has no such label.
- It does not help when the run's pods land on another node: the room was taken first, or the placement's required rules leave out the placeholder's node.
- The run's pods are still made new and checked before start. It is not instant.
- A `ResourceQuota` in the runs namespace counts placeholders. A quota refuses a pod at create and evicts nothing, so a run can be refused while placeholders hold the quota. Size it for runs plus every placeholder.

## Cost

- Each placeholder holds its pool's room plus a proxy's share, all the time.
- Size 0, or removing a pool, deletes its placeholders. Changing a pool's image deletes them too, and the pool refills after 5 minutes. Turning warm pools off deletes the leftovers at the next boot.
- Every replica reconciles every 10 seconds. Names are fixed and every delete names the exact pod it read, so replicas need no leader.

## On the agent-sandbox backend

- A placeholder is a plain pod on this backend too, checked as on the plain backend. The agent-sandbox controller never makes one.
- The run's own agent pod is still a fresh gated `Sandbox`. The placeholder only held room on a node.

## Why a warmed pod is not handed to a run

A placeholder is already running, and the start check reads back a pod that is held, so a running placeholder cannot pass it. It also lacks parts of the run that can only be added when a pod is created, such as its environment, its volumes and its proxy address, and most of a pod's spec cannot be changed afterwards. So a pool does not give the run the placeholder. It removes the placeholder, and the run's pods are made new on the room it held, preferring that node. Whether this saves time on your cluster, which pulls images over its own network, shows in `wardyn_run_start_warm_seconds`: compare the `claimed` runs with the `no_ready` ones. No number is claimed here.

## Not built

- The agent-sandbox `SandboxWarmPool` and `SandboxClaim` objects, and handing a run a pod that already ran:
  - a pod that already ran cannot pass Wardyn's check before start;
  - its secrets and proxy address cannot be added after it starts;
  - the upstream controller needs NetworkPolicy write rights in every namespace.

## Troubleshooting

| Symptom | Cause | What to do |
| --- | --- | --- |
| No placeholder appears | The egress canary has not proven NetworkPolicy in the namespace. | Fix the CNI; see [re-checks after boot](kubernetes-known-gaps.md#re-checks-after-boot). |
| No placeholder appears, and one warning shows every 5 minutes | A create was refused (a missing PriorityClass, a default PriorityClass, or a webhook), or a webhook changed the placeholder: it added something, or rewrote the image (a registry mirror or a digest pin). Or a pod without the pool's labels holds the name the pool makes next: see "A pool stops short of its size" below. | Read the warning. The pool tries again after 5 minutes. A pool holds no room while a webhook rewrites its image. |
| Placeholders are made and deleted over and over | Replicas run different pool settings during a rollout. | It stops when the rollout ends. |
| Runs start on other nodes | The room was taken, or the placement leaves out the node. | Expected: see what it saves, above. |
| A pool stops short of its size, and its warning every 5 minutes names a pod | A pod without that pool's labels holds the name `wardyn-warm-<pool>-<n>`: another workload's pod, another pool's, or a placeholder whose `wardyn.component` label was removed. Wardyn leaves it alone, and the pool makes no more placeholders until it is gone. | When another workload owns the pod, choose a different pool name, or agree with the pod's owner before you remove it. Otherwise delete the pod, or recreate it under another name. |
| No placeholder appears, and each pass warns that `wardyn-warm-deny` was not made by Wardyn | A NetworkPolicy of that name without both of Wardyn's labels is in the runs namespace, whatever its rules. | Delete that policy, or recreate it under another name. Wardyn then makes its own at the next pass. |
