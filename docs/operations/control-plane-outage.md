> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Control-plane outage: what keeps running and what to do

- This page is for an operator whose Wardyn database, or every Wardyn server, is down, and for the steps once Wardyn is back.
- A running sandbox does not need Wardyn to keep running. New work waits until Wardyn is back.
- Which runs are kept when Wardyn is back is in [After a control-plane outage](run-lifetime.md#after-a-control-plane-outage).

## What keeps running, and for how long

- A run's proxy renews its run token at least every 15 minutes, and the token lasts an hour ([`renew.go`](../../internal/egress/proxy/renew.go), [`lifetime.go`](../../internal/identity/lifetime.go)).
- On a run this server started, Wardyn keeps the record of some requests before sending them: an added credential, a method other than GET, HEAD or OPTIONS, an approval release, or an unreadable tunnel. When it has not kept the record in 5 seconds, the request is refused with a retryable 503.
- A 4xx answer from the control plane refuses such a request at once, with no wait.
- When only the audit write fails, `wardynd` keeps that record in its audit spool and the request goes through. A spool that does not take the row answers 503.
  - The token check and the run lookup come first and read Postgres. While Postgres is unreachable, the request is refused with a retryable 503.
  - The server turns this check on when it can verify that the proxy image is a Wardyn release of 0.12.0-rc.1 or later. A tag on a mirror is not enough by itself.

| Activity | While Wardyn is unreachable | Where |
|---|---|---|
| Allowed network | Keeps working for the run's outage allowance, 60 minutes by default, then pauses until Wardyn checks the run again. A strict run stops instead ([`outage`](../POLICIES.md#outage--outagecontrols)). A request that is recorded first is refused sooner, as below | [`self_lapse.go`](../../internal/egress/proxy/self_lapse.go), [`reserve.go`](../../internal/egress/proxy/reserve.go) |
| Allowed network on a registered runner | As above. An older runner agent stops the proxy 65 minutes after the last renew and keeps the agent. A full decision spool can refuse requests sooner ([runner offline](../runner-offline.md)) | [`manager.go`](../../internal/runner/offline/manager.go) `leaseTokenLeft` |
| An MCP server in its own sandbox | As the first row, but its proxy cannot recover an expired token: after a longer outage, [restart the server](run-lifetime.md#after-a-control-plane-outage) | [`internal_mcp_auth.go`](../../internal/api/internal_mcp_auth.go) `mcpSandboxRoutes` |
| A Docker runner that restarts | Each run keeps its network until the lapse time the runner saved from that run's last lease | [`manager.go`](../../internal/runner/offline/manager.go) |
| Credentials Wardyn adds to requests | A static credential is served as it is. A leased one is served with the last value the proxy got, at most 15 minutes past its lease and never past the credential's own expiry. `WARDYN_PROXY_STALE_CREDENTIAL_MAX` shortens that | [`inject.go`](../../internal/egress/proxy/inject.go) `staleCredentialMax` |
| Git credentials from the broker | Refused, cached ones too, once the proxy has gone 30 minutes without renewing its token | [`git_broker.go`](../../internal/egress/proxy/git_broker.go) `brokerOfflineBound` |
| Hosts granted by an approval | Served for up to 2 minutes after the last answered re-check, then dropped. No new approval can be decided | [`approvals.go`](../../internal/egress/proxy/approvals.go) `maxApprovalStaleness` |
| Open terminals, desktops and SSH | Each checks its person's access every 30 seconds. A check with no answer ends the session once the session budget runs out: 30 seconds by default, at most 120 | [`attach_authority.go`](../../internal/api/attach_authority.go) |
| Idle stop | No run is idle-stopped while its registered runner cannot reach the server, or for 25 minutes after the database is back. A run's end and maximum age still apply | [`lifecycle.go`](../../internal/lifecycle/lifecycle.go) |
| Audit rows | Written to `wardynd`'s fallback spool, and sent to Postgres once it answers. On Kubernetes the spool is on the pod's `/tmp` unless `persistence.enabled` is set, so a rescheduled pod loses it | [`auditspool.go`](../../internal/api/auditspool.go) |

- The 25 minutes are `WARDYN_LAPSE_RECOVERY_GRACE` ([ENV](../ENV.md#wardyn_lapse_recovery_grace)).

## What waits until Wardyn is back

- A new run, a revive, a policy or governance change, an approval decision and a sign-in, in the console or the CLI, each write to the database, so each is refused until it answers.
- A kill or an end is a database write too. Make it as soon as Wardyn is back.

## What not to do

- Do not restart `wardynd` while the identity provider is down. With sign-in set up, `wardynd` reads the provider's settings at start. If a known issuer's provider does not answer, sign-in stays closed until it does. Any other failure, or a new issuer, makes it exit within its 30-second start budget ([`boot_deps.go`](../../cmd/wardynd/boot_deps.go), [`oidc_pending.go`](../../cmd/wardynd/oidc_pending.go)).
- Do not clear `WARDYN_OIDC_ISSUER` to make it start. People then cannot sign in through the identity provider, and the route that revokes their sessions is not mounted ([`session_revocations.go`](../../cmd/wardynd/session_revocations.go) `sessionRevocationsFor`).
- On a server reached only on loopback with no admin token, clearing it also turns on local mode, which takes every request as the local operator ([`boot_local_mode.go`](../../cmd/wardynd/boot_local_mode.go)).
- On Kubernetes, do not redeploy or reschedule `wardynd` while the database is down. Without `persistence.enabled`, the audit rows waiting in its fallback spool go with the pod ([`auditspool.go`](../../internal/api/auditspool.go)).
- Do not start `wardynd` on a restored database before reading [After restoring the database](#after-restoring-the-database).

## Revoking someone's access during an outage

With the database down, nothing can be revoked in Wardyn: every revocation is a database write.

1. Rotate every forge and cloud key the person could reach. Wardyn cannot revoke an operator-managed personal access token or SSH key: it is rotated only at the forge ([`revoke.go`](../../internal/broker/revoke.go) `revokeNote`).
2. Disable the person at the identity provider.
3. As soon as Wardyn is back, revoke their sessions and kill their runs: offboard them from step 2 in [Ownership and offboarding](ownership-and-offboarding.md).

| Until then, they keep | Until |
|---|---|
| A credential already in their run's proxy | A leased one, at most 15 minutes past its lease; a Git credential, 30 minutes without a renew; a static one, until it is rotated at its source |
| A GitHub installation token already handed out | It expires, at most an hour after it was minted |
| An operator-managed personal access token or SSH key | It is rotated at the forge |
| An environment or file secret, or a cloud credential, in their sandbox | It is rotated at its source, or the cloud credential expires |
| Their runs' allowed network | As in [the first table](#what-keeps-running-and-for-how-long) |
| An open terminal or SSH session | The session budget runs out; a revocation ends it at the next answered check |

## After restoring the database

- A restore, or a failover to a standby that lost its last commits, leaves every run started since then with no row.
- The orphan sweep removes a sandbox that no run row owns: on the server's own Docker and Kubernetes, and on every connected runner ([`reconcile.go`](../../internal/api/reconcile.go) `sweepOrphanedSandboxes`).
- `WARDYN_ORPHAN_SWEEP_HOLD` keeps such sandboxes on the server's own Docker only, with a hold of at most 24 hours ([ENV](../ENV.md#wardyn_orphan_sweep_hold)).
- A held sandbox has its proxy and agent stopped and its files kept. It has no record, so its work is copied out only with host access, before the hold ends.

1. Stop every `wardynd` replica. While the database you are replacing can still be read, record its revocation high-water mark, as step 0 of [Restore them](../OPERATIONS.md#restore-them) says.
2. Before any `wardynd` starts on the restored database, set `WARDYN_ORPHAN_SWEEP_HOLD` on every replica, for example to `24h`.
3. Restore as in [Restore them](../OPERATIONS.md#restore-them), step 3b included, then start `wardynd`.
4. On the Docker host, copy out what you need from each held sandbox, then unset the hold.

## When an outage can still remove a sandbox

| Case | What happens | Where |
|---|---|---|
| A run on the server's own Kubernetes, lost to a long outage, on a namespace whose NetworkPolicy check is not proven | Ended and torn down when Wardyn is back. On a proven namespace it keeps its agent pod and can be revived. On a registered Kubernetes runner, its owner can copy work out while `kept_copy_out` is true ([Kubernetes keep](run-lifetime.md#kubernetes-keep-revive-restart-and-pause)) | [`run_lost.go`](../../internal/api/run_lost.go) |
| A headless run on an organisation runner, lost to a long outage | Ended, as before | [`run_lost.go`](../../internal/api/run_lost.go) |
| A server run lost outside the three cases Wardyn reads as an outage | Ended, as before ([the three cases](run-lifetime.md#after-a-control-plane-outage)) | [`run_lost.go`](../../internal/api/run_lost.go) |
| A sandbox with no run row, after a restore or a lossy failover | Removed by the orphan sweep, except on the server's own Docker while the hold lasts | [`reconcile.go`](../../internal/api/reconcile.go) |
| A held sandbox with a staged AWS profile, after `wardynd` restarts | Removed | [`orphan_hold.go`](../../internal/runner/docker/orphan_hold.go) |
