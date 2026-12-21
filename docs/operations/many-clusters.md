> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Many clusters: one control plane, many runner clusters

- One Wardyn control plane can place runs in many Kubernetes clusters. Each cluster runs its own [organisation runner](k8s-runners.md) that dials the control plane outbound; the control plane never reaches into a runner's cluster.
- This page is the reference layout, what each team owns, and the limits that hold today.
- Its building blocks are [runner pools](runner-pools.md), [sites](sites.md) and [organisation runners](k8s-runners.md).

## The layout

| Part | What it is |
|---|---|
| Admin cluster | Runs the control plane with Postgres. For more than one replica, see [High availability](high-availability.md). |
| One runner per cluster and architecture | Each runner is a `wardyn-runnerd` release serving one architecture (`amd64` or `arm64`) and one set of runs namespaces. A mixed cluster installs two releases. |
| One pool per isolation tier | An organisation pool holds the runners of one tier, for example a general pool and an isolated pool. A use policy names who may use it. |
| Barrier floor | A policy's or governance profile's `min_confinement_class` keeps a run from starting below a tier. |
| RuntimeClass route | A pinned RuntimeClass whose `scheduling` names the isolated nodes sends CC2 and CC3 pods to them. |
| Runner names | The runner's name says which cluster, region and architecture it is. |

## Set it up

1. In each cluster, install one organisation runner: [Install](k8s-runners.md#install). Set `fullnameOverride` to a name for that cluster, such as `wr-<cluster>-<region>-<arch>`, because the Install sample's value would register every cluster under one name.
2. Make one organisation pool for each tier: `wardyn runner pool create --name <name> --scope organization`. A pool with no use policy admits everyone who may launch remote runs, so do not add runners yet.
3. Narrow each pool's users with its use policy, `PUT /api/v1/runner-pools/{id}/use-policy`. It can name a unit, a person, a group or a user type. Under `WARDYN_GOVERNANCE_SECOND_HUMAN` the write only queues for a second human ([admin-only writes](admin-only-writes.md)): wait until it is approved and the pool shows the policy.
4. Then add the runners: `wardyn runner pool add <pool> <runner>...` ([Runner pools](runner-pools.md#runners-and-pools)).
5. For the isolated pool, taint and label its nodes and pin the RuntimeClass: [An isolated pool for barrier runs](k8s-runners.md#an-isolated-pool-for-barrier-runs).
6. Set `min_confinement_class` to CC2 or CC3 on the policies or profiles whose runs must stay isolated ([policy keys](../POLICIES.md), [Which barrier for which agent](../CONFINEMENT.md)).
7. Optionally name places with [sites](sites.md), which group pools and admin drives and give a site a default pool.

- The runner registers under the chart's full name. That is `fullnameOverride` when set. Otherwise it is `<release>-wardyn-runnerd`, or the release name alone when that already contains `wardyn-runnerd`.

## Where isolated runs go

- A pool only offers the barriers its runners offer. A run whose `min_confinement_class` is CC3 goes only to a runner that offers CC3, and is refused when none does.
- The RuntimeClass `scheduling` is what places the pod: Kubernetes adds the class's node selector and toleration to pods of that class only. The taint is what keeps other pods off the pool.
- The pool's own barrier list can also refuse a barrier: `runner_pool_barrier_not_allowed`.
- Wardyn picks among the runners that can take a run by a fixed score over the pool, the run and the runner, not by name or order.

## Runner names are the cluster identity

- A runner's name is the one it registered with. The chart passes its full name, and the control plane stores it at registration.
- The name is on the runner list, and the `run.create` audit row records `runner_id` and `runner_name`, and `runs_namespace` for a Kubernetes runner.
- The name is what the runner reports about itself. The security operator who claims it sees it, and should check it.
- A runner proposes labels at registration, for example cluster and region, and a security operator confirms them ([install step 7 and the chart values](k8s-runners.md#install)). A pool has no labels of its own.

## What each team owns

| Team | Owns |
|---|---|
| Platform (admin cluster) | The control plane, Postgres, pools, use policies and sites. |
| Cluster team | The runner's release, its runs namespace, its nodes and taints, its RuntimeClasses, and its NetworkPolicy enforcement. |
| Security operators | Minting the runner's token, claiming the runner by its fingerprint, and the barrier floors. |
| Each team that launches | Its runs, inside the pool its use policy admits. |

## Upgrading a runner with manual RBAC

A runner installed with `rbac.create=false` gets no RBAC from `helm upgrade`. Before any upgrade that adds a verb:

1. Render what the new chart would apply, with the release name, namespace and values you installed with: `helm template <release> deploy/helm/wardyn-runnerd -n <namespace> -f <your values file> --set rbac.create=true --show-only templates/rbac.yaml`. The binding's subject is the runner's ServiceAccount, named for the release's full name (`<release>-wardyn-runnerd`, or your `fullnameOverride`).
2. Apply the ClusterRole, the ClusterRoleBinding and every Role and RoleBinding by hand: one Role per runs namespace, one in the runner's own namespace and one per `workloads.namespaces` entry.
3. Then run `helm upgrade`. The runner refuses to start while a verb is missing and names it.

Do this in every cluster. Details: [RBAC order](k8s-runners.md#rbac-order).

## Limits

| Limit | What holds |
|---|---|
| Drives | A run with drives follows the placement rules below. |
| Drive types | A `host_path` drive bound to one runner and a Mac disk drive mount on a registered runner. A pre-provisioned claim (`k8s_pvc_static`) kept on an organisation cluster runner mounts there alone. Any other PVC or Docker volume drive does not. |
| Organisation cluster runners | They are registered runners, so they take no run with drives not bound or kept on them. With `features.org_runner_drives` on, a kept drive mounts there, in the runs namespace its place names ([Drives kept on this runner](k8s-runners.md#drives-kept-on-this-runner)). |
| Managed PVC drives | A team that needs a managed PVC drive (`k8s_pvc`) runs in the control plane's cluster. |
| Runner drain | `wardyn runner drain` stops new runs on a runner and leaves its running runs alone: [the maintenance steps](k8s-runners.md#upgrade). |
| Runner labels | A runner has labels (proposed by the runner, confirmed by a security operator), but a pool has none. |
| Kata | Not proven. Check egress from a CC3 run on a Kata pool yourself ([known gaps](kubernetes-known-gaps.md)). The chart README lists shared (ReadWriteMany) drives under Kata as unknown: [Kubernetes runner substrate](../../deploy/helm/wardyn/README.md#kubernetes-runner-substrate-k8senabled). |
| Replicas | With `WARDYN_PEER_URL` set and an https `WARDYN_CONTROL_PLANE_URL`, a replica passes calls for a registered runner to the replica that holds its session: [what stays on that replica](high-availability.md#what-b1-routes). With either missing, keep one control-plane replica. |
| Runs namespace | A runs namespace belongs to one runner and cannot be shared between releases. |

- Remote-hosted runners are the control plane's own Docker host or Kubernetes cluster.
- Placement of a run with drives: if all its drives are bound to one of the person's own runners in the pool, it stays on that runner. Any other run with drives keeps only remote-hosted runners, when the pool has them.
- Before cluster maintenance, drain its runner with `wardyn runner drain`, and undrain it afterwards.
- A drain takes effect at once, with no second-human hold. Removing it from a pool instead can queue under second-human governance of the pool's use policy, and returns while it is still a member: check the pool's members.
- A cluster that refuses the runner's node list, or whose network plugin does not enforce NetworkPolicy, cannot host a runner: [Requirements](k8s-runners.md#requirements).
