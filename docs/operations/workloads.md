> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Workloads: a run Wardyn keeps declared

- A workload is a named, declared run that Wardyn keeps running for its owner, a person or a [service identity](api-tokens.md#service-identities).
- You write it as a file and apply it with `wardyn apply`, or as a `WardynWorkload` resource that a Kubernetes organisation runner reports.
- A workload grants nothing. Every launch is the ordinary run-create path under the owner, so your walls, your organisation's ceiling and the pool's limits apply unchanged.

## What a workload is

| Part | What it holds |
|---|---|
| Name | Unique for its owner: a lowercase DNS label that starts with a letter, at most 63 characters |
| Owner | The caller of an apply, or `service:<name>` for a resource a bound namespace reports |
| Source | `api` for the CLI and API, `k8s` for a custom resource. One name has one source, or the apply is `409` `workload_source_conflict` |
| Intent | What to run: exactly the `intent` of a `kind: Run` document ([Run documents](../sdk.md#run-documents)) |
| Generation | Counts spec changes. `current_generation` is the one the current run was launched from |
| Digest | The hex SHA-256 over the intent, `run_in` and `restart_key`. An apply with the same digest changes nothing. The security tier reading another owner's workload does not get it |
| Policy pin | The launch policy digest every launch must resolve to, empty for none. Only `PUT` and `DELETE /workloads/{name}/policy-pin` write it; an apply keeps it. The security tier reading another owner's workload does not get it |
| Run | The current run. `state` is its state, with its service health when it has a [service](../SERVICES.md) block, the worse of two with [Wardyn's own check](../SERVICES.md#wardyns-own-check) |

- An owner holds at most 100 workloads (`422` `workload_cap_reached`).
- The store must be Postgres. Any other backend answers `501` `workloads_unavailable`.
- A workload is not a schedule or a queue. It has one current run, and it starts a run only when its spec is ahead of its run.
- It is one run: no replicas, no autoscaling, and a service's health is the sandbox's own claim ([Health is the sandbox's claim](../SERVICES.md#health-is-the-sandboxs-claim)). Replicated production agents belong on the sandbox controller directly.

## The workload file

A file holds one or more YAML or JSON documents, separated by `---`. A field Wardyn does not know is refused, and so is a name used twice in one file. A number with a leading zero or a binary one (`010`, `0b101`) is refused: write it in decimal.

| Field | Meaning |
|---|---|
| `api_version` | `wardyn/v1` |
| `kind` | `Workload` |
| `name` | The workload's name |
| `description` | At most 200 characters. It is not part of the spec: changing it starts no run |
| `run_in` | The unit, by id or name, the run is launched in |
| `restart_key` | At most 64 characters, opaque. Changing it starts a fresh run of the same intent |
| `intent` | The run to keep, required. The whole spec is at most 256 KiB |

```yaml
api_version: wardyn/v1
kind: Workload
name: web
description: the web tier
intent:
  experience: background
  workload: {kind: command, command: make serve}
  no_repositories_or_drives: true
  inline_policy: {eligible_grants: []}
```

- The server normalises the intent through the same door as `POST /templates/import`, so a YAML and a JSON copy of one spec store the same bytes.
- The run is titled with the workload's name and carries its description.
- The intent's `inline_policy` is laid onto the deployment default ([sdk.md](../sdk.md#run-documents)), so the stock default's `github_token` grant comes with it, and a local runner refuses that grant. Name `eligible_grants: []`, deliver `github_token` via the org in the delivery policy, or use a `policy_id` without org-held grants.
- `wardyn apply` also reads a `wardyn.dev/v1alpha1` `WardynWorkload`: the fields above sit under `spec`, and the name is `metadata.name`. The namespace is ignored, and the workload is yours with source `api`.

## The CLI

| Command | What it does |
|---|---|
| `wardyn apply -f FILE` | Stores each workload the file names, and starts a run when it is new or changed |
| `wardyn diff -f FILE` | Prints a unified diff of the stored workload against the file, from the server's preview. Writes nothing. A service identity's token may run it |
| `wardyn delete -f FILE` | Ends each workload's run and deletes the workload |
| `wardyn workload list` | Lists `NAME`, `OWNER`, `SOURCE`, `STATE`, `GENERATION` (current/latest), `RUN` and `REFUSED` (the last refusal's reason) |
| `wardyn workload get NAME` | Prints the workload, its document and status, as JSON |
| `wardyn workload restart NAME` | Starts a fresh run of the stored spec, then ends the old one |
| `wardyn workload pin NAME DIGEST` | Pins your workload to a launch policy digest, the one `wardyn apply --dry-run` prints. A later launch whose policy resolves to another digest is refused; a launch refused as it is made leaves the current run running |
| `wardyn workload unpin NAME` | Clears the pin |
| `wardyn workload delete NAME` | The same as `wardyn delete -f`, by name |
| `wardyn workload binding create\|list\|delete` | Binds a namespace to a service identity. [Security tier](#bind-a-namespace) |

- `-f -` reads standard input. `FILE` is required.
- `workload list|get|restart|delete` take `--owner` for an administrator, or a service identity's sponsor, who acts on another owner's workloads. A `security_admin` may list, get and delete them but not restart one (below). `list` takes `--limit`, `--offset` and `--json`.
- Authentication is unchanged: `WARDYN_URL`, `WARDYN_TOKEN` or your stored sign-in. A pipeline uses a service identity's token, which reaches only that identity's own workloads. It can `apply`, `diff` and `apply --dry-run`; see [Apply from a pipeline](../CI.md#apply-from-a-pipeline).

### apply

| Flag | Meaning |
|---|---|
| `--dry-run` | Writes nothing. Prints what the apply would do per workload, the diff and the setup checklist. Exits `1` when an apply would be refused. `--json` adds `preview`. Excludes `--wait`. A service token may run it |
| `--wait` | Follows each launched run: until it is running for a service, until it ends for any other workload |
| `--timeout` | Gives up waiting after this long, `30m` by default. The run is not ended |
| `--json` | Prints the results as a JSON array, with progress on stderr |

- Each workload prints one line: `workload/web created run <id>`, `workload/web updated run <id>`, `workload/web unchanged`, or `workload/web refused <reason>: <sentence>`.
- The server's warnings for a launched run print on stderr as `  warning: …`.

| Exit | When |
|---|---|
| `0` | Every workload applied, with or without a new run |
| `1` | A workload was refused (its spec is stored) |
| `2` | A usage error: unknown flag, missing `-f`, unreadable file or invalid document |
| `3` to `5` | Request failed as for any `wardyn` command: other `4xx`, `5xx`, network (auth: `2`). [Exit codes](../CI.md#exit-codes) |
| `124` | `--wait` timed out |
| `--wait` outcome | The run's own exit, as `wardyn run --wait`. A service that ends before it is running exits `1` if FAILED, else `2` |

`wardyn diff` exits `0` when every workload equals the stored one, `1` when any differs or is not stored yet, and `2` or more on an error. A file that does not parse, a spec the server refuses and a spec the apply would be refused exit `2`. Against a server without the preview route, both commands print one note on stderr and compare client side, which cannot see those refusals.

## Preview an apply

`POST /api/v1/workloads/{name}/preview` takes the body of `PUT /api/v1/workloads/{name}` and answers what the PUT would do. It stores nothing and starts nothing. A service identity's token may call it, for its own workloads. `?owner=` may name only the caller; any other owner is `400` `workload_invalid`.

| Field | Meaning |
|---|---|
| `op` | `create`, `update` or `none` (a `description`-only change is `none`) |
| `outcome` | `created`, `updated` or `unchanged`; empty with a `refusal` |
| `changes` | Each changed field by path, with `op` `add`, `remove` or `change`, and `from` and `to`. Never `null` |
| `launch` | `would_launch` (`replaces` is the run that ends), `none`, or `would_refuse` with the launch's `reason` and sentence |
| `refusal` | The `409` or `422` the PUT would answer, in a `200` so `changes` show |

- A preview is one read: another apply can change the workload after it.
- A launch refused at a gate that audits may leave the dry-run audit row a refused `POST /runs/preflight` leaves.
- It cannot see two launch refusals: the image or devcontainer inputs, and an identity-provider `422`.
- Each preview that owes a launch counts against the caller's preflight rate; over it, the answer is the preflight's `429`.

## What an apply does

| You apply | Outcome | Run |
|---|---|---|
| A new name | `created` (`201`) | A run starts |
| The same intent, `run_in` and `restart_key` | `unchanged` | Nothing starts. A changed `description` is stored; no `workload.apply` audit row is written |
| A changed intent, `run_in` or `restart_key` | `updated` | The new run starts, then the old run is killed with `run.kill` reason `workload_replaced`. The audit row is `workload.replace` |
| A changed spec whose new run waits in its pool's queue | `updated` | The old run ends only once the new one is running. If the new run ends before it was running, started from the queue or not, the old run is taken back and a refusal is recorded |
| A changed spec whose old run holds a slot the new run needs | `updated` | The old run ends at once, so the service is down until the new run starts |
| An unchanged spec whose last launch, or queued replacement, was refused | `unchanged` | Launched again, like a restart: the spec is ahead of its run |
| An unchanged spec whose run has ended | `unchanged` | Nothing. An ended run is restarted with `wardyn workload restart`, never relaunched by an apply |

- `?owner=` may name only the caller; any other owner is `400` `workload_invalid`.
- `--dry-run` also prints `launch policy digest: <hex>` under each workload that is owed a launch. That is the digest `wardyn workload pin` takes.
- The new run is created before the old one is ended. When a newer spec replaces a run that is not running yet, that run ends. The old one waits for the newer if that one queues.
- If the old one holds a slot in the newer run's pool, it ends at once instead. A run already starting is then kept until the newer one runs.
- Each run a workload launches carries the SPIFFE ID `spiffe://<trust domain>/workload/<owner>/<name>/run/<run id>` for its life, so a gateway can admit every run of the workload by the ID up to and including `/run/` ([The claims a gateway receives](ai-gateway.md#the-claims-a-gateway-receives)). During a replacement, and longer while the replacement waits in its queue, it and the run it replaces both hold the prefix.
- A refused launch is not an error: the answer is a `201` when the apply created the workload and a `200` otherwise. The spec is stored at its new generation, and the old run keeps running.
- The answer carries `launch.state` `refused`, with the create path's own `reason` and sentence. The ceiling, a pool's limits and the unit walls all refuse here as they refuse `POST /runs`.
- The workload records `last_refusal` (`generation`, `reason`, `message`, `at`) until a launch succeeds. A `security_admin` reading another owner's workload gets the `reason` without the `message`. The audit row is `workload.launch_refused`.
- A workload with a policy pin launches only when its policy resolves to the pinned digest. Otherwise the launch is refused with `workload_policy_pin_mismatch`, and `last_refusal` names both digests. A launch refused as it is made starts no run, and the current run keeps running. Pin the new digest to accept the change.
- The digest covers the stored policy the intent names, or the default, its `inline_policy` and `overrides`, the owner's ceiling, walls and boundary, and what the intent's workspaces, repositories, components, tool rules and size add to them. Known limits lists what it does not cover.
- A launch that waited in its pool's queue is held to the pin again when it starts. Off the pin, its run ends with that reason.
- Two applies that race leave one run: the launch that loses is ended with reason `workload_replaced`, or stores no run when it would have waited in a queue. A custom resource's launch whose namespace binding is deleted while its run starts is ended with reason `workload_binding_deleted`.
- A changed spec applied while an older launch is still starting is launched at once. The older launch's run is ended with reason `workload_replaced`, also when the changed spec's launch is refused.
- With several runners serving one bound namespace, the runner that last applied a workload is the one whose removals count. If that runner is down but still in the pool, remove it from the pool so another can take over.
- `workload restart` is recorded as `workload.restart`. Only the owner, the service identity's sponsor or a super admin may restart; a `security_admin` gets `404`, because a restart launches as the service. A person's workload starts at their next apply.
- A restart that is not the owner's own request launches only while the service identity is not suspended or retired, its sponsor is unchanged and the sponsor's access is not revoked.
- A custom resource's workload restarts under the namespace binding that holds now. A binding deleted since, or one without authority, refuses it `workload_binding_inactive`: a `200` with that `launch.reason`, kept as `last_refusal`.
- The daemon's 30-second sweep retries a launch whose claim lapsed, as the bound service under the same binding rule, at most once every 60 seconds. A refused launch waits for the resource's next report.
- Deleting a workload removes the row, then ends its run with reason `workload_deleted`. The owner, the service identity's sponsor, a super admin or a `security_admin` may delete.
- Every read of a workload carries `can_restart`: whether the caller may restart it by the rule above. The console hides Restart when it is `false`. `GET /workloads?run_id=<id>` lists only the workload whose current run that is, to a caller who may list it.
- `GET /workloads/{name}/history[?owner=]` returns the workload's `workload.*` audit rows, newest first: `time`, `action` (`apply`, `launch`, `replace`, `launch_refused`, `restart`, `delete` or `policy_pin.set`), `generation`, `run_id`, `ended_run_id` and `reason`. The same callers read it as `GET /workloads/{name}`; a service identity's token does not. A name applied again after a delete shares the old history. The console's drawer shows only launches, replaced runs and refusals.

## Kubernetes: the WardynWorkload resource

A Kubernetes organisation runner can watch namespaces for `WardynWorkload` resources, so a GitOps tool keeps the workloads. The runner reports what it sees. Wardyn decides what it means and writes the answer to the resource's status.

- It needs an [organisation runner on Kubernetes](k8s-runners.md). A Docker or remote runner has no resource path; `wardyn apply` works on every substrate.
- The resource is only an authorisation key and a status carrier. Its run pods go to the pool's runs namespace on that runner, not to the resource's namespace.
- A resource's workload is owned by the bound service identity, as `service:<name>`, with source `k8s`.

A platform that can hand pod construction to Wardyn governs a workload by rendering a `WardynWorkload` in place of its
own Deployment. Wardyn builds the pod, so every container in it is held by the run's walls. A workload made of
several containers puts them in `intent.containers` ([Extra containers](../sdk.md#extra-containers)); the
namespace's service identity needs an image grant for each image.

Wardyn does not take over pods it did not create, with one exception: a namespace the operator names as governed. There it
holds each new pod at admission and checks it against a run created for it. It releases the pod only if it matches ([Adopted
pods](kubernetes-adopted-pods.md)).

What the platform gives up:

- Its pod spec. An extra container takes a name, an image, a command, ports and a size: no env, probes, init
  containers or volumes of its own. It runs as user 1000, and Wardyn picks the node and the sandbox class.
- Its namespace. The run's pod is in the pool's runs namespace on the runner, so nothing reading pods, logs or
  readiness in the resource's namespace sees it. A service there reaches the agent only through a `ui_apps`
  app declared `inbound: true`.
- A runner-less install. The resource needs an organisation runner on Kubernetes.
- Kubernetes volume drives. A `k8s_pvc` drive is refused on a runner placement in this release.
- Fast feedback at scale. A status can lag a change by up to 30 seconds, and a namespace with more than 1000
  resources sends no full-list sync (see [Known limits](#known-limits)).

### Bind a namespace

A binding says: the resources of namespace N, on the runners of pool P, launch as service identity S. It is standing authority, so it is made by a signed-in person with the security role, never with an API token or the admin token.

Anyone who can create or update a WardynWorkload in a bound namespace launches runs as the bound service identity, under its ceiling and with its credentials, while its sponsor is active. Every runner in the bound pool can apply, replace and delete that service identity's Kubernetes workloads, so bind a namespace only to a pool whose runners you trust as much as the service.

1. Make the service identity, with a sponsor ([Service identities](api-tokens.md#service-identities)).
2. Apply the CRD, [`wardyn.dev_wardynworkloads.yaml`](../../deploy/helm/wardyn-runnerd/crds/wardyn.dev_wardynworkloads.yaml). Helm installs it once from `crds/` and never upgrades it, so apply it by hand before the `helm upgrade` in step 3 (the runner refuses to boot without it) and on each chart upgrade.
3. Set `workloads.namespaces` in the runner chart to the namespaces to watch. The chart adds a Role and RoleBinding per namespace: `get`, `list` and `watch` on `wardynworkloads`, and `patch` on `wardynworkloads/status`. No Secret, nothing cluster-wide.
4. Bind the namespace:

```sh
wardyn workload binding create --pool <pool> --namespace team-a --service web-bot
```

5. Commit the resource to `team-a`.

- With `rbac.create=false`, apply the per-namespace Roles before the runner image starts. The runner refuses to boot without them.
- `--pool` takes an organisation pool's id or name. A person's own pool is refused (`422` `workload_binding_pool_scope`): its runners are personal, and a personal runner must never launch as a service. A namespace is bound once per pool (`409` `workload_binding_conflict`).
- The binding records the identity's sponsor and launches as them. It is refused (`409` `service_identity_inactive`) while the sponsor's access is revoked (a sign-out that keeps their tokens does not count), even if a co-sponsor's is not.
- Bind only pools whose runners are all in the one cluster the namespace belongs to. The binding names a namespace, not a cluster: a runner of the pool in another cluster that reports a resource in a namespace of the same name launches as the service too.
- A runner serves a pool in one runs namespace, `runs_namespace`, fixed when the runner is added to the pool ([Runner pools](runner-pools.md)). That is where the pods go; the binding's namespace is only where the resource lives.
- The organisation finds a binding through the reporting runner's own pools. If a runner is in two pools that bind one namespace, the older binding wins.
- A resource may name a `runner_pool_id` in its intent, but only the bound pool's. The binding chooses the pool.

The binding stops being authority when any of these happens. The spec is still recorded, nothing launches, a resource's delete or a full list removes no workload, and a running run keeps running.

| Cause | Result |
|---|---|
| The service identity is suspended | The next owed launch is refused: phase `BindingInactive`, reason `workload_binding_inactive`. Until a launch is owed the phase follows the run, for example `Running` |
| The identity's sponsor changed since the binding was made | The same |
| The sponsor's access is revoked (a sign-out that keeps their tokens does not count) | The same |
| The identity is retired | Its bindings are deleted |

To bind the namespace again, delete the binding and create it again with the identity's current sponsor. `wardyn workload binding delete ID` ends the namespace's launching; the runs it started continue. A run that was still starting when the delete answered is ended (`run.kill` reason `workload_binding_deleted`), and its launch is refused `workload_binding_inactive`. A run still waiting in its pool's queue ends `FAILED` with `workload_binding_inactive` instead of starting, unless it was queued before the upgrade to this version finished.

### What the runner reports

- The runner reports every resource when a namespace's informer has synced, when its session to the organisation comes up, and every 10 minutes.
- Between those it reports a resource that is added, or whose `metadata.generation` changed, and one that is deleted. A status write changes no generation, so it reports nothing.
- Each full report ends with the names the namespace holds. The organisation deletes the workloads of that namespace the list omits, with audit `via` `k8s_sync`. This catches a delete missed while the runner was down.
- Events from one runner draw on an allowance on each replica that refills at 10 events a second and holds up to 6000 events. Past that, an event is refused (`runner.event.refuse`, code `rate_limited`). A busy runner can lose the end of a full report, and a later full report sends the current resources again.
- A refused delete is the exception when its namespace holds over 1000 names, which sends no sync, or lies in the lost end of a runner's full report. That workload stays until the resource changes again or an admin deletes it. Split such a runner's namespaces across runners.
- Deleting a resource deletes its workload and ends its run. There is no finalizer on the resource.
- An admin or security admin may delete a `k8s` workload through the API. The resource writes it back at the next full report unless it is gone too. Anyone else gets `409` `workload_managed_by_k8s`.

### The status Wardyn writes

The organisation sends a status for each resource whose status changed, in a sweep every 30 seconds, and again for all of a runner's resources when it becomes READY. It also sends one at once after a launch and for a resource it cannot record. Wardyn never reads a resource's own `status`.

The runner writes `status` and nothing else, only to the resource named by the answer: its `metadata.uid` and its `metadata.generation` must equal the answer's. An answer for a resource deleted and recreated under the name, or for a spec since changed, is dropped. The write carries the resource version it checked, and a conflict is read again up to three times.

| `status` field | Value |
|---|---|
| `observedGeneration` | The `metadata.generation` the answer is for |
| `phase` | One of the phases below |
| `runID` | The current run, when there is one |
| `reason`, `message` | A Wardyn reason token and its sentence, on a refusal. Up to 512 bytes of message |
| `conditions` | One `Ready` condition: `True` only in phase `Running`, `reason` the phase, `message` when set, and `lastTransitionTime` moves only when `Ready` flips |

`kubectl get wardynworkloads` shows `Phase`, `Run` and `Age`.

| Phase | Means |
|---|---|
| `Pending` | The current spec has no run yet, or its run is starting |
| `Queued` | The run is waiting in the queue |
| `Running` | The run is live and its service, if any, is not unhealthy. A paused run or a stale check reads "service health unknown" in `message`, with the last check |
| `Unhealthy` | The run's service health, or Wardyn's own check, is unhealthy |
| `Completed` | The run completed |
| `Ended` | The run ended another way: failed, killed or stopped |
| `Refused` | The launch of this spec was refused. The previous run keeps running |
| `Invalid` | The spec is not a workload Wardyn accepts |
| `NotBound` | No binding names this namespace on any pool. `reason` is empty. A namespace bound only on a pool this runner is not in gets no status |
| `BindingInactive` | The namespace's binding no longer carries authority |

| `reason` | Phase | Cause |
|---|---|---|
| `workload_invalid` | `Invalid` | The spec has an unknown field, or the intent fails the run-document door. The message names the first problem |
| `workload_invalid` | `Invalid` | The runner cannot report it: the spec is over 256 KiB or the name is not valid |
| `workload_pool_mismatch` | `Refused` | The intent names a `runner_pool_id` other than the pool the namespace is bound on. Nothing is recorded |
| `workload_binding_inactive` | `BindingInactive` | See [Bind a namespace](#bind-a-namespace) |
| `workload_source_conflict` | `Refused` | The service identity already holds a workload of that name from the API or another namespace or pool |
| `workload_cap_reached` | `Refused` | The identity holds 100 workloads |
| The create path's reason | `Refused` | The launch was refused, for example by the ceiling. [sdk.md](../sdk.md#reason-branch-on-this-never-on-errors-prose) lists the reasons |

### Argo CD health

Argo CD reads a resource's health from Lua in its `argocd-cm` ConfigMap. This check maps the phase to Argo's health and treats a status for an older spec as still progressing.

```yaml
data:
  resource.customizations.health.wardyn.dev_WardynWorkload: |
    local hs = {}
    local status = obj.status
    if status == nil or status.phase == nil then
      hs.status = "Progressing"
      hs.message = "Waiting for Wardyn to report this workload"
      return hs
    end
    if status.observedGeneration ~= obj.metadata.generation then
      hs.status = "Progressing"
      hs.message = "Waiting for Wardyn to report this spec"
      return hs
    end
    local phase = status.phase
    if phase == "Running" or phase == "Completed" then
      hs.status = "Healthy"
    elseif phase == "Pending" or phase == "Queued" then
      hs.status = "Progressing"
    else
      hs.status = "Degraded"
    end
    local message = phase
    if status.reason ~= nil and status.reason ~= "" then
      message = message .. ": " .. status.reason
    end
    if status.message ~= nil and status.message ~= "" then
      message = message .. ": " .. status.message
    end
    hs.message = message
    return hs
```

| Phase | Argo health |
|---|---|
| `Running`, `Completed` | Healthy |
| `Pending`, `Queued` | Progressing |
| `Unhealthy`, `Ended`, `Refused`, `Invalid`, `NotBound`, `BindingInactive` | Degraded |
| No status yet, or a status for an older generation | Progressing |

Do not use the `Ready` condition for health: a completed workload is `Ready=False`.

## Known limits

> [!WARNING]
> A resource the runner cannot send gets no status. The runner logs `workload not reported` at warn level, with the namespace, name, operation and error, and sends nothing to the organisation. The resource shows no error.

- That covers a spec over 256 KiB and a name that is not a lowercase DNS label starting with a letter, of at most 63 characters. Read the runner's log, not the resource.
- A resource that grows past the cap after it was reported keeps its last recorded spec running. Its status stays as it was, so the Argo check above reads it as Progressing.
- A namespace holding more than 1000 resources sends no full-list sync. The runner logs `workload sync not sent`, and a resource deleted while the runner was down is not pruned.
- The schema leaves `intent` open on purpose, so `kubectl apply` accepts a spec that Wardyn then marks `Invalid`. Read the status after an apply.
- A status can lag a change by up to 30 seconds. A report made while the runner's session is down is dropped, and the next full report, at most 10 minutes later, carries it.
- A change to a binding takes effect at the next report of each resource, not at once.
- A pin needs the workload, so a new workload's first launch is not held to one.
- Deleting a workload deletes its pin. A workload applied again under that name starts unpinned. For a custom resource, whoever can delete and re-create the resource can drop the pin this way without the service identity's token. Pin again after the first launch, and watch `workload.delete`.
- A launch policy digest is comparable within one Wardyn version. An upgrade can change the digest of the same policy, and each pinned workload's next launch is then refused until it is pinned again. After an upgrade, preview each pinned workload with its `restart_key` changed to read its new digest.
- Any change to the policy a pinned launch resolves refuses it, a narrowing too.
- The pin does not hold what is added as the run starts, such as hosts from the site configuration, the run's git credentials and its model provider. The run's own `policy_digest` includes them, so it is not the launch policy digest.
- The digest covers the size a launch asks for, or the default size it gets, within its policy, the owner's ceiling, its pool and the deployment's limits, never the size a runner gives it.
- The digest does not cover the confinement class a launch gets above its policy's minimum, such as one the organisation's default, the governance profile's confinement floors or the pool's runners set. It does not cover the run's lifetime limit either.
- A custom resource's workload has no preview. The digest its launch resolves to is named in the refusal a launch off its pin records (`last_refusal`).
- Only a server of this version or later holds a launch to its pin. While an upgrade rolls out, or after a downgrade, a pinned workload can launch without the check.
- A launch that was being made, or was waiting in a queue, when the pin was set, changed or cleared keeps the pin it had then, or none.
- A replacement that waited in the queue of the pool its old run held a slot in has already ended that run. If its start is refused for the pin, the workload has no run until its next launch.
- `wardyn apply --dry-run` prints a launch policy digest only for a workload that is owed a launch: a new or changed one, or one whose latest spec has not launched. To read the digest of an unchanged workload, dry-run the file with its `restart_key` changed.
- A launch the dry run refuses before its policy is fully resolved, for example because no runner can take it, shows no digest.
- Extra containers run on Kubernetes runners only; a workload with `intent.containers` bound to a pool of Docker runners is refused at each launch with `placement_capability`.

## Audit

[AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md) has the rows: `workload.apply`, `workload.launch`, `workload.launch_refused`, `workload.replace`, `workload.restart`, `workload.delete`, `workload.policy_pin.set`, `workload_binding.create` and `workload_binding.delete`. A row from the resource path carries `via` `k8s` or `k8s_sync`, and the runner, pool, namespace and resource uid.

## Where it lives

| Part | Code |
|---|---|
| The file and its limits | [`pkg/client/workloads.go`](../../pkg/client/workloads.go) |
| Apply, restart, delete | [`internal/api/workloads.go`](../../internal/api/workloads.go) |
| Bindings | [`internal/api/workload_bindings.go`](../../internal/api/workload_bindings.go) |
| Resources, status and the sweep | [`internal/api/runner_workloads.go`](../../internal/api/runner_workloads.go) |
| The runner's watch and status write | [`cmd/wardyn-runnerd/workloads_k8s.go`](../../cmd/wardyn-runnerd/workloads_k8s.go) |
| The wire, phases and bounds | [`internal/runnerwire/rpc.go`](../../internal/runnerwire/rpc.go) |
| The CLI | [`cmd/wardyn/apply.go`](../../cmd/wardyn/apply.go), [`cmd/wardyn/workload.go`](../../cmd/wardyn/workload.go) |
