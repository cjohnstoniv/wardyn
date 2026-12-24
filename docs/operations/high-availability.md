> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# High availability: what a second replica still hits

- High availability is supported on Kubernetes with the control plane's own Kubernetes runner: [turn it on](../OPERATIONS.md#turning-it-on).
- **With registered runners, set `WARDYN_PEER_URL`**: a replica that does not hold a runner's session passes calls for it to the one that does ([doors](#what-b1-routes)). Without it, or without the internal TLS listener (an https `WARDYN_CONTROL_PLANE_URL`), keep one replica ([what that means](#running-one-replica)).
- This page lists every known blocker for a second replica, its state, and what to do until it is closed.
- When the database or every server is down: [Control-plane outage](control-plane-outage.md).

## Blockers

| Id | Blocker | State | Meanwhile |
|---|---|---|---|
| B1 | A registered runner holds its session with one replica. With `WARDYN_PEER_URL` set, the other replicas pass calls for it to that replica. | Narrowed in 0.11.0. Without `WARDYN_PEER_URL` or the internal TLS listener, a launch on another replica is refused `runner_offline`, or `runner_pool_no_eligible_member` in an organisation pool, and Setup status warns. | Set `WARDYN_PEER_URL` on every replica (the chart does under `ha.enabled`). The [doors and residuals](#what-b1-routes) follow. |
| B2 | A kill, end or stop_proxy served by a replica that does not hold the runner's session is queued for the runner. | Shortened in rc.8. The replica that holds the session now ends it when another queues an action, so the runner reconnects and reads the action at once. A lost notice costs the old wait, until the runner next reconnects. | The kill still revokes the run's credentials at once. Until the runner reads the action, the agent keeps the egress it has cached. |
| B3 | High availability needs the control plane's own runner to be Kubernetes, even when every run goes to organisation runners. | By design. The Docker driver keeps per-process maps, and boot refuses `WARDYN_HA` with any other runner. | Use `k8s.enabled`. |
| B4 | A registered runner's completion watcher is claimed only by the replica holding the runner's session. Any replica may still end a task run whose agent never started, or an interrupted macOS VM preparation. | Closed in 0.10.1 ([`store_watcher.go`](../../internal/store/store_watcher.go) `ClaimStaleRunWatchers`). | Nothing to do. B1 still applies. |
| B5 | Per-replica caps multiply by the replica count: SSH and UI connections, rate limits, the attach-session cap, `via_org` bytes, runner-stream handshakes and exact request slots. | By design, documented. [Exact request slots](#exact-request-slots-b5) say how a run's waiting requests can use up its share. | Size each cap times the replicas: [What stays per replica](../OPERATIONS.md#what-stays-per-replica). |
| B6 | The audit spool is on the pod's `emptyDir`. A node failure loses what that pod had spooled and not yet drained. | Residual, documented. | Keep audit in Postgres. The spool is only the fallback for a failed write. |
| B7 | Upgrades use `Recreate`. Every replica stops before the new ones start. | By design: an upgrade is not zero-downtime. A mixed-version window is tracked in #3467. [Mixed versions and rollback](#mixed-versions-and-rollback-b7) gives the approval consequences. | Plan an upgrade as downtime. If replicas of two versions do run together, finish the rollout before reviving a run: a 0.9.8 replica can undo the revive's token cut. |
| B8 | Run event ids count per replica, so a `Last-Event-ID` does not resume a stream on another replica. | Documented in [`internal/api/run_events.go`](../../internal/api/run_events.go), and closed as a docs fix in #2793. | Do not resume a stream across replicas. |
| B9 | On a Postgres failover, advisory locks can overlap briefly, and a credential refresh in flight can be lost. | Residual, documented. | The person signs in again: [Residual risks](../OPERATIONS.md#residual-risks). |
| B10 | Three small states are per replica: the live-revive rate bound, the Azure DevOps Entra access cache and the Walls view's topology snapshots. | Minor. The first two are tracked in #3661 and #3663. | Nothing to do for the first two. With more than 1000 runs in the Walls view, keep a browser on one replica. Otherwise its counts stop refreshing, and it says they may be out of date. |
| B11 | `wardyn-runnerd` is one replica, held by its state lock. | By design. Runner redundancy is a second runner in the pool. | [Organisation runners in a Kubernetes cluster](k8s-runners.md). |

## Exact request slots (B5)

- A request held by `effect: approve_each` takes one exact slot from before its body is read until it is sent or gives up.
- An organisation relay engine has 4 slots. A wardynd replica has 16, shared by every run's engine on it.
- So one run's waiting requests can hold its engine's whole share. A fifth run asking while four runs hold 4 each is refused busy until one is decided or times out.
- That fails closed: the request is not sent. The caps are per replica, so size them times the replicas.

## Mixed versions and rollback (B7)

- This applies when you override `Recreate` and replicas of two versions run together. The events run in this order.
- First, an older replica takes a raise from the outgoing proxy and searches the run's pending approvals for a match. It does not check the stamp.
- If it finds an existing pending approval stamped for the current policy, it hands that row to the outgoing proxy. If it finds none, it inserts a new row with no stamp. A non-exempt row with no stamp can never be decided.
- Second, a person decides the reused row. This release's server accepts it, since the row is current.
- Third, the older replica's poll returns that answer to the outgoing proxy. For the length of the rollout, that proxy can spend an approval while it still enforces the previous policy.
- An older replica's rejoin and poll close nothing.
- An older replica's own decision on an approval raised under an earlier policy is rejected by the database (`WA001`). The approval stays pending and no `approval.cancel` row is written.
- The break-glass switch `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true` boots an older binary on the new schema. After a break-glass downgrade, a non-exempt approval the old binary newly inserts can never be decided; the three exempt kinds are unaffected, and rows from before the downgrade keep their stamps.
- The exempt kinds are `credential_reauth`, `human_takeover` and `file_download`. The supported rollback is to restore the pre-upgrade dump.

## What B1 routes

In 0.12.0 the calls listed below go through the replica that holds the runner's session, and tests with two replicas cover them. A Mac or local window's input holds on every replica. One replica still holds each runner's session, by design. If it stops, the session drops and the runner retries with a delay that grows to 60 seconds ([restart](#what-a-restart-or-an-upgrade-does)).

- The holding replica runs these calls on the runner's session: a launch and its lease, attach, exec, SSH, app gateway connections, a desktop, a computer's folders and a revive.
- Opening a Mac or local window is not one of them: the request must reach the replica that holds the runner's session. Any other replica answers `409` `mac_window_not_here` ("Wardyn couldn't reach this Mac's runner from here. Try again in a moment."), so retry until the request lands on the holder.
- Every replica reads whether a runner is online from its holder row in Postgres, and its capabilities from the holder.
- A holder whose `WARDYN_PEER_URL` was ignored at boot records no address, so the other replicas read its runners as offline. It still serves them itself.
- A replica that cannot reach the holder still lists the runner online in `GET /api/v1/runners`, with no capacity, classes or `network_policy`. Its calls for that runner fail as offline.
- If so, check that the replica reaches the holder's `WARDYN_PEER_URL` and that both trust the same internal CA.
- A request refused at the other replica's door logs `wardynd: runner peer request refused` there, with a class: `expired` for clocks, `bad_mac` for the peer key. A TLS or connection failure logs no class.
- Tests with two replicas show that a replica reaches the runner through the replica that holds its session. They cover a launch and its lease, exec, attach, SSH, an app gateway connection, a desktop, a computer's folders, a revive and a capabilities read. The Mac and local window input lease is tested across replicas too.
- A kept Mac machine's delete and a Mac disk drive's delete, asked of any replica, reach the Mac through the replica that holds its session. A run that ends on any replica has its runner erase the run's resident secrets at once, through that replica.
- The sweeps that retry these, push workload statuses and take runner retirement steps run only on the replica that holds the runner's session, so one replica does each. They run as often as with one replica: workload statuses every 30 seconds, the rest every minute.
- A Mac or local window holds the run's input on every replica. The replica that opens it records it in Postgres and tells the others: every browser desktop with control of the run ends, and one opened while the window is open only watches.
- So opening a window waits up to 3 seconds for the other replicas. A replica that cannot read that record for 2 seconds ends its browser desktops with control. A window whose replica cannot renew the record for 4 seconds closes, with reason `lease_lost`, once every replica runs this release (an older replica neither claims nor fences).
- A desktop or pause for a VM another replica created is judged by either machine kind's capabilities.
- Replica clocks must agree to within 10 seconds. The sender sets a peer token's expiry 20 seconds ahead on its own clock, rounded down to the second. The receiver refuses as expired an expiry already past, or more than 30 seconds ahead, on its own clock.
- So a sender up to 10 seconds ahead of the receiver is always admitted, and one 11 seconds or more ahead, plus the call's transit time, is always refused. Behind, the limit is 19 seconds less the transit time.
- While the internal CA rotates, a call between replicas on different CAs fails. The runner still lists online there, with no capabilities, and its calls fail as offline. It ends when the last replica has restarted.

## The database

- Every replica uses the one Postgres primary that [`WARDYN_PG_DSN`](../ENV.md#wardyn_pg_dsn) names. The chart deploys none: you run the database and its standby ([state stores](../OPERATIONS.md#state-stores)).

| Wardyn needs | Why |
|---|---|
| A direct connection, or a pooler in session mode, never in transaction or statement mode | `wardynd` holds advisory locks for the life of a connection ([`locks.go`](../../internal/db/locks.go)) and listens for notifications on one ([`livebus.go`](../../internal/livebus/livebus.go)). A pooler that hands that connection to another client breaks both |
| A standby that has every committed write: synchronous replication | A failover to a standby that lost its last commits is a restore to an earlier point. Runs started since then have no row, and the orphan sweep removes their sandboxes |

- The orphan sweep runs on the server's own Docker and Kubernetes and on every connected runner ([`reconcile.go`](../../internal/api/reconcile.go) `sweepOrphanedSandboxes`).
- After a restore or such a failover, follow [After restoring the database](control-plane-outage.md#after-restoring-the-database).
- On a failover the advisory locks can overlap briefly (B9).
- Setups that meet these needs: a managed Postgres with a synchronous standby and automatic failover, or CloudNativePG or Patroni with at least one synchronous replica.
- The project's own tests do not yet fail a database over to a standby. One Postgres with no standby suits an evaluation: its outage is an outage of Wardyn.

## A suspension

- A suspension tells every replica at once; each drops its reused app sessions. An open terminal re-checks its credential every 30 seconds.

## Before turning on AI gateway identity

- Identity is off by default, so nothing in this section applies until an admin turns it on for a provider ([what it is](secrets-and-keys.md#the-ai-gateway-identity-key)).
- Finish the rollout first. A call on a route that signs is refused, never sent unsigned, while any part below is older.

| Still on the older version | What happens |
|---|---|
| A `wardynd` replica | It has no mint route, so it answers as an unregistered path and that call is refused. |
| The `wardyn-proxy` image | It refuses the config's new key, so the run fails at start. |
| A remote runner's `wardyn-runnerd` | It does not report the setting, so the run is refused rather than called unsigned. |

- Each replica notices the change within 30 seconds. A run started in that window can have calls refused for up to about a minute: those 30 seconds, then up to 30 more before its proxy asks for a token again.
- Rotating the key stops every replica, so plan it as downtime: [Rotating the key](secrets-and-keys.md#rotating-the-key).

## Running one replica

- One replica is the chart's default: `replicas: 1` ([`values.yaml`](../../deploy/helm/wardyn/values.yaml)), and the chart refuses more unless `ha.enabled` is set.
- Without `WARDYN_HA`, a second `wardynd` exits at boot, because the first holds the database's single-instance lock ([`cmd/wardynd/single_instance.go`](../../cmd/wardynd/single_instance.go)).
- One replica has no standby. While its pod restarts or is rescheduled, the console, the API and new launches are down.

### What a restart or an upgrade does

| Event | What happens | Code |
|---|---|---|
| Upgrade | The old pod stops before the new one starts, so an upgrade is downtime (B7). Kubernetes waits up to 85 seconds for the old pod to stop | [`deployment.yaml`](../../deploy/helm/wardyn/templates/deployment.yaml) `strategy: Recreate` and `terminationGracePeriodSeconds` |
| Start | `/healthz` answers only after wardynd's 30-second database connect and its migration, which `WARDYN_MIGRATE_TIMEOUT` bounds at 5 minutes by default. The startup probe is sized to outlast both | The `startupProbe` block in the same file |
| A run live across the restart | Output the new process does not hold is read back from the substrate when that is possible and safe. Otherwise a `capture_gap` row is written | [`internal/api/run_output_final.go`](../../internal/api/run_output_final.go) `prepareRunOutput` |
| A registered runner | Its session drops. The runner retries with a delay that starts at 1 to 2 seconds, grows, and stops growing at 60 seconds | [`internal/runnerwire/client.go`](../../internal/runnerwire/client.go) `Client.Run` |
| Audit rows while Postgres is unreachable | They go to a fallback spool. It is on the pod's `/tmp` volume by default, which survives a container restart but not a reschedule. With `persistence.enabled` it is on the data volume (B6) | The `WARDYN_AUDIT_SPOOL` block in the same `deployment.yaml` |

### What the health endpoints report

| Endpoint | Probe | Reports | Fails when |
|---|---|---|---|
| `/healthz` | Liveness, startup and, by default, readiness. Liveness checks every 10 seconds and restarts the container after 3 failures; readiness marks the pod not ready after 3 failures | `status: ok`, the version, the sign-in options, the runner, the confinement classes and the eBPF sensor's verdict. A signed-in caller also gets the substrates and the components. An unreadable or slow Postgres leaves out the sign-in help text | The process does not answer within the probe's limit, 3 seconds or 1 for the startup probe: it is down or still starting ([`healthz.go`](../../internal/api/healthz.go)) |
| `/readyz` | Readiness where `readinessProbe.path` is `/readyz`, every 10 seconds, not ready after 3 failures. The console polls it for its database banner | A Postgres ping with a 3-second limit. `200` with `{"status":"ok"}`, or `503` with `{"status":"error","postgres":"unreachable"}` | Postgres does not answer. Where readiness reads it, the pod leaves the Service, so with one replica the Service has no ready pod ([`security_headers.go`](../../internal/api/security_headers.go) `handleReadyz`) |

- `/readyz` does not cover the sandbox runner. A runner fault shows on `wardyn_runner_up` and the `substrate_health` row of `/setup/status` instead ([Monitoring](monitoring.md#substrate-and-sweep-health)).
- A Postgres that refuses connections or stops answering does not restart the pod, because `/healthz` still answers.
- `/healthz` gives up each of its Postgres reads after half a second. Against a Postgres that stops answering, it answers in about 1.5 seconds at worst, inside the 3-second limit. That is longer than the startup probe's 1 second, so a Postgres that stops answering before startup passes still fails startup.
- A sensor read given up reads as unreadable. A site-settings read given up drops the help text.
- The connections those reads gave up are dropped, and the pool opens new ones when Postgres answers again, so the server carries on without a restart.
- With the chart's default readiness, a Postgres that refuses connections or stops answering leaves the pod Ready, so the console stays reachable and shows its database banner.
- With two or more replicas and the default readiness, a replica that alone loses Postgres stays in the Service, and its requests that need the database fail.
- `readinessProbe.path: /readyz` takes only that replica out instead. When every replica loses Postgres, the Service then has no ready pod, and the console is unreachable.

### What to watch

| Signal | Reads as |
|---|---|
| Pod restarts, and the pod's Ready state | A restart is the downtime in the first table. Not ready means the readiness path is failing: `/healthz` by default, `/readyz` where `readinessProbe.path` sets it |
| `wardyn_store_up` | 0 means Postgres did not answer the same ping `/readyz` makes |
| `wardyn_runner_up` and the `substrate_health` row | The control plane's own runner stopped answering, which `/readyz` does not show |
| `wardyn_sweep_last_tick_seconds` | A background sweep that stopped ticking |
| `wardyn_audit_spool_lines` | A value that never returns to 0 means the spool is not draining |
| A registered runner's log line `runner still offline, retrying` | The runner has no session to the control plane. It repeats every minute until it reconnects |

- The metric names and their meanings are in [Monitoring](monitoring.md#counters-and-gauges).
- Recovery from a lost database is in [Recovery rehearsal](recovery-rehearsal.md).
