> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Run lifetime: lease, extend, revive, ends

- How a run's lease is captured, extended and ended, and what reviving a kept run can and can't do.
- The full audit contract for every event named here is [`docs/AUDIT-ACTIONS.md`](../AUDIT-ACTIONS.md)'s `run.end.set`, `run.wait_budget.set`, `run.ended`, `run.ended.expired`, `run.lost`, `run.lost.expired` and `run.revive` rows.
- [Delegation](delegation.md#when-a-running-run-loses-access) says when a running run loses each kind of access it was given.

## Capturing the lease

Every run captures a **lease** at create:

| Part | Holds |
| --- | --- |
| Run limits | Its owner's per-user-type run limits, resolved off the owner's user, groups and user type through the same governance-profile resolution as [Multi-user](../OPERATIONS.md#multi-user-who-can-change-what). |
| End | `ends_at`; `null` is "no end," only where the ceiling allows it. |
| Decision-wait budget | `wait_budget_sec`; it does not bound a run's start, see [Start deadlines](../OPERATIONS.md#the-start-deadlines). |

- The limits a run captures at create are its ceiling: extending or shortening the lease is bounded by them, not by the profile's current shape. A profile tightened later reaches the run too: within about a minute, the run's limits, end and decision wait are cut to the tighter values, and a loosened profile never raises them.
- A run's length is counted on the database's clock, and the lease sweep judges its end by that clock, so a server whose clock is off does not move that end.

## Extend

`PATCH /runs/{id}` moves a run's `ends_at` and `wait_budget_sec` — the run's owner, or a super admin acting with the owner's own authority, never a security admin's own ceiling.

| Change | Rule |
| --- | --- |
| Moving the end LATER, within the captured maximum | Always allowed |
| Shortening it, granting "No end," or changing the wait | Needs the captured `user_changes_limits` gate; an over-ask is capped at the limit and the response says so |
| A run already kept by its own end, still inside its files grace | Allowed — moving `ends_at` into the future is the first step toward reviving it |
| A run kept by its own end, past its files grace | Refused: "its end cannot be moved" — start a new run |

- Every extend also re-checks the owner's CURRENT authority over the run's agent, workspaces, model provider, stored policy and git provider, and that the owner's profile still allows the run's placement (`placement_denied`).
- An owner who has since lost one of those gets the extend refused, naming the capability — exactly as a revive does.

## End

A run's lease ends it, or someone ends it now.

- **End run** (the console button, or `POST /runs/{id}/kill`) ends it at once, with no grace, tearing down broker credentials, identity and the sandbox together. Any admin may, not only the owner or a super admin.
- **Kept**: when `ends_at` passes, the periodic lease sweep stops the run and, substrate and grace allowing, keeps it:

| Component | When the run is kept |
| --- | --- |
| Agent container | Stopped (not removed) |
| Proxy | Stopped and removed, so the run has no network |
| Approvals and credentials | Pending approvals are cancelled; broker credentials get a best-effort, audit-only revoke |

- The run's own identity is not revoked, so the run stays `RUNNING` and holds its quota slot until `WARDYN_ENDED_RUN_GRACE` (default 7 days; `0` tears the run down at once) or an End run.
- A run lost to an outage or a reboot (`run.lost`) is a separate path. After a control-plane outage that includes a headless run on the server's own Docker.
- See [After a control-plane outage](#after-a-control-plane-outage) and [Revive](#revive).
- `run.ending_soon` warns at 24h, 1h and 10m before the end.
- A kept run's token is refused all the same: every `/internal/*` door refuses it (ended, or lost to a reboot or an outage) with `403` and an `authz.denied` row, reason `run_kept`. Nothing can mint a credential, resolve an injection or decide an approval with it.
- Only the four tail uploads (the recording, the scan results, the captured SSO cache and the egress proxy's last decisions) are still accepted, for five minutes after the run was kept. A revive gives the new proxy a fresh token.

### At the lifetime cap

The cap (`lifetime_cap_at`) is a run's hard end. An extension never passes it, and a run launched under an elevation is capped at the elevation's end.

- From the cap, every request the run's sandbox makes to the organisation is refused (`authz.denied`, `run_terminal`, with `lifetime_cap_at`), its token is not renewed, and its pending approvals cannot be decided (`409 approval_run_past_lifetime`).
- Within a minute the lease sweep kills it (`run.kill`, `max_lifetime_reached`).
- The four tail uploads are still accepted for five minutes from the cap.

At the kill:

| What | Outcome |
| --- | --- |
| The sandbox and its network | Gone |
| Pending approvals | Cancelled |
| Azure DevOps run tokens and broker credentials | Revoked |
| An Azure DevOps credential on the Entra lane, and a cluster token | Live only in the run's proxy and cut with it, not revoked; a cluster token lasts at most 10 minutes |

- A queued run whose cap passed while it waited ends without starting.
- A kept run past its cap cannot be revived. This holds when the cap passes while the revive is in progress.
- A run in a unit its owner has left, an elevation's unit after the elevation ends for instance, cannot be revived or restarted from the queue.
- An elevation revoked early does not end runs already started under it: they still end at the elevation's end.
- Not recalled: env and file secrets already handed to the sandbox (they go with it) and anything a person copied out of the run.

### Where the proxy config lives while kept

No container holds the proxy's rendered configuration at rest: its per-run TLS-MITM CA private key, its run token and any authenticated upstream-proxy URL.

- On Docker the proxy reads the configuration from its stdin once at start, so neither the container's config nor its environment carries it, and the proxy is removed when the run is kept.
- Kept for a revive instead is one database row per run (`run_proxy_configs`), sealed with AES-256-GCM under the `wardyn-run-config-key` boot key.
- The secret store holds that key under its own key-encryption key like every boot key (a `-rewrap` or `-rotate-age-key` moves it with the rest).
- The row is deleted when the run goes terminal, with a purge at boot and on the orphan sweep's cadence behind it (threat model residual 59).
- The run's sealed sandbox spec (`run_sandbox_specs`), kept so a paused run can be moved, is deleted after it, in a statement of its own, and by the same purge.
- The kept agent container still holds whatever the agent wrote to its own writable layer for the whole grace window. Nothing on the run's page or in the admin runs list reports how much that is today.

- A run with no stored proxy config (one started before the row existed) can't be revived: `409`, start a new run. It runs, ends and is torn down as before.
- `WARDYN_PROXY_IMAGE` must name a proxy image from the same release as wardynd: an older proxy doesn't read its config from stdin and exits at start.

## After a control-plane outage

When the database or the server is unreachable, a run's proxy cannot renew its token. Its network pauses at the run's outage allowance, or stops under strict terms ([outage terms](../POLICIES.md#outage--outagecontrols)).

- Once Wardyn is back, the proxy recovers its token by itself (`run.token.recover`) and the run goes on, never marked lost. Until it does, the lapse sweep leaves the run unmarked, by default for up to 25 minutes after the outage ends.
- An MCP server in its own sandbox has a proxy and a token of its own, and that token is not recovered. After an outage longer than the token's one-hour life, the server's network stays paused although the run goes on.
  - Select **Restart** for the server on the run's page. It gets a fresh sandbox and token.
  - When the run is lost or ends, its MCP servers end with it.
- A run whose proxy does not recover is marked lost when its token lapses (`run.lost`, reason `outage`). The rest of this section is about those runs.

| Where the run runs | After an outage |
| --- | --- |
| The server's own Docker | Kept, headless runs too: the proxy is stopped, and the agent and its files stay. |
| The server's Kubernetes | Kept on a namespace whose NetworkPolicy check is proven: the proxy stops and the agent stays, with no network, until revived. Elsewhere, or if started before 0.11.0-rc.4, `FAILED` and torn down ([details](#kubernetes-keep-revive-restart-and-pause)). |
| Registered runners | Unchanged. An interactive run, and a headless run on a person's own runner, are kept; a headless run on an organisation runner is ended as before. |

- A run is read as lost to an outage, and kept, in three cases. Any one is enough:
  - the server is recovering: it started, or the database became reachable again, within `WARDYN_LAPSE_RECOVERY_GRACE` (default 25 minutes);
  - none of the server's own runs has renewed for 20 minutes;
  - at least five of them, and at least a quarter, lapsed within 30 minutes (`WARDYN_LAPSE_MASS_MIN`, `WARDYN_LAPSE_MASS_SHARE`).
- Outside those cases a proxy that dies on its own is ended as before.
- The agent keeps running with no network.
- An agent that exits while its run is kept does not end the run. The exit is recorded when the run is revived (within about two minutes), or the run ends at its own end, at its maximum age, or when someone ends it.
- A kept Background task is still ended at its own end.
- [Revive](#revive) brings a kept run back.
- The first pass that keeps an unattended run writes one `run.lapse_sweep.hold` audit row per outage, per server process.
- [`WARDYN_ORPHAN_SWEEP_HOLD`](../ENV.md#wardyn_orphan_sweep_hold) (off by default, at most 24 hours) keeps a server Docker sandbox that has no run row, for example after a database restore, instead of deleting it.
- A held sandbox has its proxy and agent stopped, and only its files are kept. It costs disk until the hold ends.
- It has no record, so it cannot be ended or opened from the console, and is copied out only with host access.
- What to do during an outage, and after a database restore: [Control-plane outage](control-plane-outage.md).

The server records outage windows on the database's clock, from its own observations only, and keeps them for 30 days:

- `cp_outage`: no server beat for more than 30 seconds.
- `runner_link`: a registered runner's link was down.
- `server_outage`: the server's own proxies stopped renewing as a group. It needs at least two of the server's own runs; a single run whose proxy stops renewing is ended or kept as before.
- A session the server ended itself because the runner may not come back (the runner was revoked, its owner deactivated, or runners switched off) records no runner outage.
- A connection pool starved for more than 30 seconds records a `cp_outage` window while the server was up.
- A database restored to an earlier point records one window, from the restored beat to the first beat after the restore. Both cases only widen what may recover, within a 24-hour bound.
- A runner's link outage is recorded only by the server that held its session, two minutes after the link dropped.
- A link that drops less than two minutes before that server stops (a restart, a deploy or a crash) is not recorded.
- Nor is a runner that was still connected when the server stopped and cannot reach the new one: a deploy that breaks runner connectivity is not recorded as a runner outage.
- A server that stops ends its runner sessions without recording a runner outage. Only the time during which no server was running is recorded, as a control-plane outage, when it is longer than 30 seconds. Runs on such a runner end as they did before this release.

See [`WARDYN_LAPSE_RECOVERY_GRACE`](../ENV.md#wardyn_lapse_recovery_grace) for the rule in full.

## Revive

`POST /runs/{id}/revive` gives a run a NEW proxy sidecar, built from the run's stored proxy config (never from a container) with a fresh run token and the same per-run MITM CA, under the OWNER's current governance-profile denies.

| Kind | What it does |
| --- | --- |
| Proxy-only revive | For a run lost to a control-plane outage — a new proxy, without touching a running agent |
| Reboot revive | For a run lost to a reboot — also restarts the kept agent container behind the new proxy, so Claude Code can continue its conversation |

- Authority is always the owner's: an admin's click re-asserts the owner's own ceiling, never the caller's, so revive can't hand a member's run limits it doesn't itself hold.
- Nothing scopes WHO may click it beyond "any super admin," over any run in the deployment (see the threat model).

Revive is refused, nothing changed, when:

- The run's captured profile no longer exists, or now denies a host its git broker or its Azure CLI needs. A live run that is refused keeps the access it started with until it ends.
- The model credential its proxy would inject has been erased, or its provider disabled.
- The run is past its end and not yet extended — extend it first.
- The run is already kept by its own end, and either it's a task run (not interactive) or it's past its files grace — the agent can't be started again; start a new run instead.

A live run, one lost to an `outage` or a `reboot`, or a kept run that's interactive, extended past its own end and still inside its files grace, is revivable (`reviveEligible`, [`internal/api/run_revive.go`](../../internal/api/run_revive.go)).

- Admins get the same path in bulk over LIVE runs only: `POST /admin/runs/restart` ("Restart with current limits") and `GET /admin/runs/proxy-window` (listing runs on an out-of-window proxy release).
- A revived run keeps its ORIGINAL agent image: a reboot revive restarts the same, already-created agent container rather than recreating it from an agent image an operator may have since patched.
- The only way onto a newer image is to end the run and start a new one.

### Policy readback

Each proxy start, at dispatch or revive, is recorded as pending before the proxy starts. The record holds the run's policy generation and the start's fresh run token.

1. The driver answers with the SHA-256 of the exact config bytes it handed the proxy.
2. The proxy posts the SHA-256 of the bytes it loaded to `POST /internal/proxy/loaded`, on its run token, and retries until it gets a 2xx.
3. A report that arrives before the driver answers is held. The start is `enforced` only when both hashes are in and equal (`run.policy.enforced`).

The proxy is stopped (`run.policy.unconfirmed`, outcome `failure`) when:

- the driver answers without a hash (`hash_missing`), at once;
- the two hashes differ (`hash_mismatch`);
- no matching report arrives within 60 seconds of the driver's answer (`deadline`).

A create that is still running has no readback deadline. A dispatch whose start fails fails the run. A revive's failed start puts the run back to lost.

A failed start records whether its proxy stop was confirmed. Until it is, the start is unresolved, and the reconcile sweep retries the stop. The retry is for that start only: once a newer start exists, it stops nothing. The stop runs under the run's operation lock, so a revive cannot start a newer proxy between the check and the stop. While another operation holds that lock, the start waits for the next sweep.

A report counts only for the run's newest start. Its token must be that start's own token, or one renewed from it since the start: the run's current or previous token. Any other report is ignored and audited as `run.policy.report_stale`.

A start is `legacy` only when a runner's registered version, or the proxy image tag, names a release older than 0.10.0-rc.18. A legacy start runs as before, unconfirmed (`run.policy.unconfirmed`, reason `legacy`). An empty or unparsable version is not legacy. A revive that must confirm, on a substrate that cannot answer the hash, is refused before anything changes (`409 revive_readback_unsupported`).

A proxy image named by digest alone, untagged or `:latest` names no release, so it is read as current; a tag with a digest names its tag's release. On a runner, the runner's registered version decides, whatever its `--proxy-image`. A proxy from before 0.10.0-rc.18 read as current never reports, so every run on it fails at the deadline (reason `deadline`). The failure hint names this as one possible cause.

Move `WARDYN_PROXY_IMAGE`, and any runner's `--proxy-image` pin, in the same step as the server.

`GET /runs/{id}` shows the newest start as `policy_readback`: its `state`, `generation` and `confirmed_at`, without either hash. The address the agent reaches its proxy on is stored with the run for the audit and is not on the run's JSON.

### Live egress edit

`PATCH /runs/{id}/egress` narrows a live run's egress at once, by the run's owner or a super admin, with the owner's authority as for revive. The body is `{"remove_hosts": [...], "deny_hosts": [...]}`.

| Field | What it does |
| --- | --- |
| `remove_hosts` | Each entry must be on the run's allowlist. It leaves the allowlist and is denied for the rest of the run, so a later approval cannot reopen it |
| `deny_hosts` | Each host is denied for the rest of the run |

The edit never adds a host: any other field is a `400`. Adding a host to a running run stays an approval.

Where the runner cannot narrow in place, the edit falls back to a revive, which is held to fewer walls than another revive. The edit only narrows, so the owner's placement, component and model provider denies, the boundary's confinement floor and the recording-only requirement do not refuse it. The owner's denies are still re-asserted over the edited config. The `run.revive` row lists `admission_walls_skipped`.

1. The edit is refused, nothing changed, when the run is not live (`409 egress_edit_run_not_live`), another edit of it has not answered (`409 egress_edit_in_progress`), or a remove names a host not on the allowlist (`422 egress_edit_host_not_listed`). A No network run has nothing to narrow, so it is refused too (`409 egress_edit_no_network`).
2. It is also refused when the new proxy could not confirm what it loaded: no readback (`409 egress_edit_unsupported`), or a runner or proxy image known to be older than 0.10.0-rc.19 (`409 egress_edit_legacy_proxy`). An unreadable version is not refused. On Kubernetes, see item 9.
3. Otherwise the run's proxy is replaced through the revive path, rate-bounded as a live revive is. Each edited host is withheld as a profile deny is: its credential lanes go, and a host the git broker, Azure CLI or kubectl door needs refuses the edit.
4. Its `via_org` routes go too. The edited config is stored with the edit's policy generation, in one write before the new proxy starts, and the organisation's cached engine for the run is retired. The answer waits for the new proxy's policy readback: `200 {"policy_generation": N}` once that start is `enforced`.
   - That readback does not wait for the agent's own connections. On Docker the replace ends every connection the agent had open through the old proxy, so open new ones. On Kubernetes the edit applies in place (item 9).
   - New connections through the new proxy work at once, because every proxy of a run takes the run's MAC address.
   - They can still fail for up to a minute after the `200` on a runner from an earlier release, and at the first replace of a run an earlier runner started.
   - The same holds when the proxy's create or start failed with the run's MAC address and the runner made it again without one, which it logs as a warning. That run keeps the wait at that replace and at its next one.
5. Any other end stops the new proxy, and the run is lost until revived. The answer is `503 egress_edit_unconfirmed` once that stop is confirmed. If time runs out during that stop, its folder copy back and sandbox stop finish after the answer. A report from the pre-edit proxy is stale for the new start and never confirms the edit.
6. While that stop is unconfirmed the answer is `503 egress_edit_containment_unresolved`, and a sweep retries the stop. The one case nothing retries: both writes of the start's answer were refused, so it stays pending with no deadline and the answer names `readback_wait_timeout`. An operator must stop or end that run.
7. A headless run that is not on your own machine cannot be kept, so it is ended instead of lost.
8. When another revive replaced the edit's start, nothing is stopped for the edit, and the answer is `503 egress_edit_superseded`. That revive started from the edited config, which the edit stored before its replace.
9. On Kubernetes, on wardynd's own cluster or a Kubernetes runner at 0.10.1 or later, the proxy is not replaced. The edit's hosts join its deny list, which never shrinks, and the proxy refuses them at once. If the list grew, it closes proxied connections; connections to its DNS listener, which forwards nothing, stay open. The answer waits for its readback.
10. wardynd gives the proxy 15 seconds to apply the edit (25 on a runner) and 60 seconds more to confirm it. Any edit answers within 8 minutes, not counting a stalled database read. If the edit may have reached the proxy but is not confirmed, the run is stopped:
    - on wardynd's own cluster, at once;
    - on a runner, when the runner takes the stop. While the runner is away the answer is `503 egress_edit_containment_unresolved`, and the proxy keeps its last list until the stop lands or it lapses, an hour after its last renew.
11. When the proxy refuses the edit or is not listening, as while it restarts, nothing changes (`502 revive_proxy_kept_current`). So it is when its runner is offline, has not reported what it supports since wardynd restarted, or cannot reach the run's proxy pod, and that answer names the runner. Send the edit again.
12. It is refused with `409 egress_edit_unsupported`, and nothing changes, when:
    - the run started before 0.10.0-rc.20, or its proxy image is older;
    - the run is on a Docker runner that cannot replace its proxy under a generation, or on a Kubernetes runner older than 0.10.1, or its proxy pod was started by one;
    - its proxy does not hold the config Wardyn stored;
    - the edit would take away a credential lane, a `via_org` route, an MCP server or an intercepted host, which need a new proxy;
    - the run's deny list would hold more than 1,024 hosts.
13. An edit there applies only its own hosts, not governance changes made since the run started. A remove of a host an earlier edit removed is accepted, since that host is already denied.
14. The deny list is kept in the proxy pod's own volume, so a proxy container restart keeps it. It can be lost if that volume is wiped while the pod lives on, or if someone who can exec into the proxy pod deletes it. The proxy then restarts on the policy the run was launched with.
    - On a runner the list is held in the proxy pod's memory, and the proxy never restarts: its exit ends the run.
15. That proxy allows the hosts the edits denied until the next edit, which applies the whole list again and whose `run.egress.edit` row says `proxy_was_behind`, or until the run ends. A proxy restarted more than about 30 minutes into the run cannot renew its launch token, so that run ends at most 65 minutes after its last renewal.

An edit whose config cannot be stored changes nothing and keeps the run's current proxy (`502 revive_proxy_kept_current`). So does one that finds the run changed after its claim, or lost its lock before the replace and undid its record. If that undo fails, recovery tries to mark the run lost and stop its proxy. One that finds the run changed before its claim gets `409 revive_run_changed`. Its claim and lost marks are fenced on its generation; later stops are not.

Each edit past the body check writes one `run.egress.edit` row. Proxied connections drop when the proxy is replaced or narrowed in place.

## Rename

`PATCH /runs/{id}/title` lets the run's OWNER change its title. It's a display field, not part of the lease above, so it needs no captured limit and is allowed in ANY run state, including a terminal or kept one.

- The gate is OWNER ONLY (`ownsRun`), stricter than every other `/runs/{id}` route: neither an admin nor a `security_admin` may rename someone else's run — both get the byte-identical 404 a non-owner gets.
- A rename carries no security or incident-response warrant the way `GET /runs/{id}`'s inspect-or-stop bypass or the lease PATCH's owner-or-SUPER bypass do.
- The console's New Run screen prefills the title from the task's own first line (up to 80 characters, cut at a word boundary) and leaves it editable; the server itself never required one.

## Kubernetes keep, revive, restart and pause

The Kubernetes substrate doesn't implement most of the optional runner capabilities the Docker driver does. A stopped pod is gone, not kept, and a running Kubernetes run cannot be revived or restarted with current limits.

A run on the server's own cluster that is lost in an outage, and that its kind would keep on Docker, is the exception:

- It keeps its agent pod with its proxy stopped and no network. Its owner can revive it, which starts a new proxy behind the same Service, and restart with current limits works for it.
- It is kept only on a namespace whose NetworkPolicy check is proven. On any other namespace, and for a run started before 0.11.0-rc.4, it is torn down as before.
- Once a run is kept this way, its agent no longer goes with its proxy pod. Deleting that run's proxy pod by hand, before or after a revive, leaves the agent running with no network until the run ends.
- A headless run kept this way counts in the `held` field of `run.lapse_sweep.hold`, as a kept Docker run does.

The agent-sandbox backend with keep turned on is the exception for some runs ([Keep and revive](kubernetes-agent-sandbox.md#keep-and-revive)). An interactive `claude-code` or `codex-cli` run with its work folder on a kept drive is kept when its time runs out, and can be revived and restarted. No Kubernetes run is paused by Wardyn, though in an outage its proxy pauses the run's network at its allowance, as on Docker ([outage terms](../POLICIES.md#outage--outagecontrols)).

- A Kubernetes run's end and limits still fire on schedule.
- After a long control-plane outage a server Kubernetes run is ended unless it is kept as above.
- The exception is a registered Kubernetes runner. There a run lost to an outage is kept with its agent running and no network, and cannot be revived.
- Until the run's end, its owner, and nobody else, can open it to copy work out: the terminal, SSH and the Files panel's download, each where the run's policy allows it.
- Nothing can be uploaded through the Files panel. The command route (`POST /runs/{id}/exec`), UI apps, a support session and a delegated or issuer portal attach stay closed.
- A run created with the admin token or in local mode has no personal owner, so nobody can open it this way.
- `GET /runs/{id}` carries `kept_copy_out: true` for the owner while the door is open. At the run's end the run is ended and torn down.

| The owner is refused when | Answer |
| --- | --- |
| The run has reached its end or its maximum age | `409` `attach_run_kept`: "This run has reached its end, so work can no longer be copied out of it." |
| Its agent was stopped | `409` `attach_run_kept`: "This run's agent has stopped, so there is nothing running to copy work out of." |
| Wardyn has not confirmed that the network was cut, including while its stop of the run's proxy after the loss is still outstanding | `409` `attach_run_kept`: "Wardyn has not confirmed that this run's network was cut, so it cannot be opened to copy work out yet. Try again in a minute." |
| Its runner could not confirm the network was cut, and removed the sandbox | `409` `attach_run_kept`: "This run's runner could not confirm that its network was cut, so it removed the run's sandbox. There is nothing left to copy out." |
| Wardyn could not read the run's state | `409` `attach_run_kept`: "Wardyn could not check whether this run's agent is still running, so it cannot be opened to copy work out. Try again." |

- But ending, losing its sandbox, or being idle all degrade to an immediate, non-resumable teardown rather than a grace window. The pause half of [the clocks](#the-clocks-that-end-or-freeze-a-run) never applies.
- Its proxy config reaches the proxy pod through a per-run Secret staged into an in-memory volume, not stdin. That Secret lives as long as the run. A revive of a kept run puts its new proxy's config, built from the stored row, in a Secret of its own.
- The row is still written for a k8s run (and deleted with it). A live egress edit reads it and stores its denies there.

See [Kubernetes: known gaps](kubernetes-known-gaps.md) for the revive and restart refusals and the limits of a live egress edit.

## The clocks that end or freeze a run

Four clocks can end a run or freeze its agent. They are independent; the first one that fires wins. A person attached to a run holds only the first one off.

| Clock | What it does | Attached | On Kubernetes | Audit |
| --- | --- | --- | --- | --- |
| **Idle stop**, `auto_stop_after_sec` | Stops the run once it has been idle that long, plus a 30 second slack | Not stopped, as long as the attach's keepalive writes succeed | Applies | `run.autostop` |
| **Idle pause**, `pause_idle_after_sec` | Freezes the agent in place, and thaws it on presence | A person's input thaws it | Never applies: the substrate cannot freeze | `run.pause`, `run.resume` |
| **The lease**, `ends_at` | Ends the run: stopped and kept for `WARDYN_ENDED_RUN_GRACE` | Ends it all the same | Applies, but tears the run down at once instead of keeping it | `run.ended` |
| **`WARDYN_RUN_MAX_AGE`** | Stops any run older than the cap, busy or not | Stops it all the same | Applies, and also sets the pods' deadlines | `run.max_age.expire` |

**Idle stop.**

- Idleness is the age of the run's last activity: an egress call, CPU use, or an attach.
- Every attached surface resets the clock when it opens and every 30 seconds while it is held. The surfaces are the browser terminal, an SSH shell, an SSH exec, sftp or `-L` channel, and a relayed connection to an in-sandbox UI.
- So a run someone is attached to is not idle-stopped, as long as those writes succeed. They are best effort and a failed one is dropped, so a database that refuses them for long enough lets an attached run look idle.
- A run nobody is attached to is idle like any other, which is why a run can end an hour after its owner last looked at it.
- An outage does not count as idleness. For 25 minutes after the database is reachable again, and after every start of the server ([`WARDYN_LAPSE_RECOVERY_GRACE`](../ENV.md#wardyn_lapse_recovery_grace); `0` turns this off), no run is idle-stopped. Each run's idle time starts again at the start of that window (with several replicas, once for each).
- A run on a registered runner that the server has no connection to is not idle-stopped, and its idle time starts again when the runner reconnects. With several replicas, only the replica that holds the runner's connection idle-stops its runs.
- The run's end and `WARDYN_RUN_MAX_AGE` still apply in both cases.
- The value is `auto_stop_after_sec` in the run's policy. The shipped `default.json` sets `3600`; `0` and a negative value both mean never idle-stop.
- A pool's Interactive idle stop bounds it: its default applies when the policy sets none, and its maximum is never exceeded.
- A member under a positive ceiling already holds that ceiling's maximum by then (next bullet), so for a member only the pool's maximum bites; an administrator gets the pool's default.
- A member's value is clamped to the ceiling's positive maximum. The `-1` that interactive and SSH sessions use becomes that maximum too, so under the shipped default a member's session has an hour of idleness. Admins are not clamped.
- To give members a longer window, raise `auto_stop_after_sec` in the ceiling (the default policy, `defaultPolicy` in the chart). Do not set it to `0`: a ceiling of `0` removes the cap, and it also turns idle stop off for every run that does not set its own value.

**Idle pause.**

- A run is frozen only when its profile sets `pause_idle_after_sec` (at least 630 seconds is used), nothing has happened for that long, its CPU reads quiet, and its substrate can freeze its confinement class (Docker `runc` today).
- A run waiting on a decision is frozen after 15 minutes whatever the profile says.
- A paused run, for every reason (`waiting`, `idle`, `manual`, `stopped`, `resuming`), is stored `RUNNING`, and every run read (`GET /runs/{id}`, `GET /runs`) answers `state: PAUSED` for it from the moment its pause answers. `paused_at` and `paused_reason` carry the pause and its reason.
- The console and `wardyn run get` show the run as paused from them. A desktop sign-in's pause of the agent process is a separate pause, not a run pause, and sets neither.
- The proxy keeps running and the run reads `PAUSED`. An `idle` or `waiting` pause thaws when someone types into the run, attaches, or opens an SSH channel or an in-sandbox UI connection, and on `POST /runs/{id}/resume`.
- A pause a person made (`manual`, `stopped`, `resuming`) ends only with an explicit Resume. A second Resume while a stopped agent is starting answers `409 run_resume_in_progress`. The console shows that failure only while its pause is the run's current one.
- Every resume checks the owner again first. An owner deactivated or suspended since, or a suspended or retired service identity, ends the run (`identity_deactivated`, `service_identity_inactive`).
- Authority the owner no longer holds keeps the run paused, with the reason an extension would get (such as `placement_denied`). Capabilities are checked only when the owner resumes it themselves (`capability_agent`). Start a new run under the current rules.
- The run's token keeps renewing while paused: the proxy uses it to wait on a decision.
- On Kubernetes the runner cannot freeze a pod in place, so the setting is inert there and an idle run is stopped by idle stop.
- The limit is set in a governance profile's run limits; see the [profile table](../OPERATIONS.md#multi-user-who-can-change-what) for how profiles combine.

**The lease.** On the defaults an Interactive run gets a 24-hour default end, and a Background run has no `ends_at`. A governance profile's run limits set one at create, from `default_end_sec` or `max_end_ahead_sec`; the owner moves it later within the captured maximum (see [Extend](#extend)). For a service with a lifetime cap, `max_end_ahead_sec` is also the renewal unit ([Services](../SERVICES.md)).

**`WARDYN_RUN_MAX_AGE`.** Off by default (unset, `0` or negative). It is an absolute cap on a run's age since creation and is not the lease: a person cannot extend it. See [ENV.md](../ENV.md).
