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

1. In each cluster, install one organisation runner and name it for its cluster: [Install](k8s-runners.md#install). Give the release a name such as `wr-<cluster>-<region>-<arch>`: the chart registers the runner under its full name, which is the release name unless `fullnameOverride` sets another.
2. Make one organisation pool for each tier and add the runners: `wardyn runner pool create --name <name> --scope organization`, then `wardyn runner pool add <pool> <runner>...` ([Runner pools](runner-pools.md#runners-and-pools)).
3. Narrow each pool's users with its use policy, `PUT /api/v1/runner-pools/{id}/use-policy`. It can name a unit, a person, a group or a user type.
4. For the isolated pool, taint and label its nodes and pin the RuntimeClass: [An isolated pool for barrier runs](k8s-runners.md#an-isolated-pool-for-barrier-runs).
5. Set `min_confinement_class` to CC2 or CC3 on the policies or profiles whose runs must stay isolated ([policy keys](../POLICIES.md), [Which barrier for which agent](../CONFINEMENT.md)).
6. Optionally name places with [sites](sites.md), which group pools and admin drives and give a site a default pool.

## Where isolated runs go

- A pool only offers the barriers its runners offer. A run whose `min_confinement_class` is CC3 goes only to a runner that offers CC3, and is refused when none does.
- The RuntimeClass `scheduling` is what places the pod: Kubernetes adds the class's node selector and toleration to pods of that class only. The taint is what keeps other pods off the pool.
- The pool's own barrier list can also refuse a barrier: `runner_pool_barrier_not_allowed`.
- Wardyn picks among the runners that can take a run by a fixed score over the pool, the run and the runner, not by name or order.

## Runner names are the cluster identity

- A runner's name is the one it registered with. The chart passes its full name, and the control plane stores it at registration.
- The name is on the runner list, and the `run.create` audit row records `runner_id` and `runner_name`, and `runs_namespace` for a Kubernetes runner.
- The name is what the runner reports about itself. The security operator who claims it sees it, and should check it.
- There are no runner labels yet, and a pool has none either, so the name is the only identity.

## What each team owns

| Team | Owns |
|---|---|
| Platform (admin cluster) | The control plane, Postgres, pools, use policies and sites. |
| Cluster team | The runner's release, its runs namespace, its nodes and taints, its RuntimeClasses, and its NetworkPolicy enforcement. |
| Security operators | Minting the runner's token, claiming the runner by its fingerprint, and the barrier floors. |
| Each team that launches | Its runs, inside the pool its use policy admits. |

## Upgrading a runner with manual RBAC

A runner installed with `rbac.create=false` gets no RBAC from `helm upgrade`. Before any upgrade that adds a verb:

1. Render what the new chart would apply: `helm template wardyn-runner deploy/helm/wardyn-runnerd -n wardyn-runner -f values.yaml --set rbac.create=true --show-only templates/rbac.yaml`.
2. Apply the ClusterRole, the ClusterRoleBinding and every Role and RoleBinding by hand: one Role per runs namespace, one in the runner's own namespace and one per `workloads.namespaces` entry.
3. Then run `helm upgrade`. The runner refuses to start while a verb is missing and names it.

Do this in every cluster. Details: [RBAC order](k8s-runners.md#rbac-order).

## Limits

| Limit | What holds |
|---|---|
| Drives | A run with drives goes only to the pool's remote-hosted runners. |
| Drive types | A `host_path` drive bound to one runner and a Mac disk drive mount on a registered runner. A PVC or Docker volume drive does not. |
| PVC drives on organisation runners | Not in 0.11.0. They come in 0.11.1. |
| Runner drain | There is no drain. Before cluster maintenance, remove its runner from its pools with `wardyn runner pool remove`, so no new run is placed on it, then wait for its running runs to end yourself. Runner drain comes in 0.11.1. |
| Runner labels | Runners and pools have no labels, so a pool cannot be chosen or required by one. Runner labels come in 0.11.1. |
| Kata | Not proven. Check egress from a CC3 run on a Kata pool yourself, and the PVC drive case under Kata is unknown: [known gaps](kubernetes-known-gaps.md). |
| Replicas | With registered runners, keep one control-plane replica: [High availability](high-availability.md). |
| Runs namespace | A runs namespace belongs to one runner and cannot be shared between releases. |

- Remote-hosted runners are the control plane's own Docker host or Kubernetes cluster. A team that needs a shared drive runs in the control plane's cluster.
- A cluster that refuses the runner's node list, or whose network plugin does not enforce NetworkPolicy, cannot host a runner: [Requirements](k8s-runners.md#requirements).
