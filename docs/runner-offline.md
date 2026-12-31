# Runner offline enforcement

A local runner retains agents and their files after losing its organisation connection. The one exception is a Docker-hosted Linux VM whose audit spool fills: the runner ends it ([Linux VM sandboxes](operations/linux-vm-sandboxes.md#when-the-organisation-is-unreachable)). Its authenticated lease uses the organisation clock and local elapsed time. When a run's outage allowance runs out (60 minutes unless set otherwise), its proxy pauses the run's network, and brings it back by itself after a reconnect within 24 hours of the token's expiry ([outage terms](POLICIES.md#outage--outagecontrols)). The runner stops the proxy at the run's end, when a strict run's allowance runs out, or when a recovery is no longer possible, and retries failed containment. For a proxy from before 0.11.0, that is when the token lapses. Reconnecting does not extend an existing deadline. Revocation is latched locally and refuses further work.

| Event | Runner | Organisation |
|---|---|---|
| Link lost | Keeps its agents and files; the lease runs on the organisation clock and local elapsed time | A connection drop alone has no teardown effect |
| Outage allowance runs out | The proxy pauses the run's network and keeps the agent; under strict terms the runner stops the proxy | Holds the run for its proxy to recover its token; ends a strict run |
| Recovery is no longer possible, or the run ends offline | Stops the proxy and retries failed containment on every pass of its 1-second loop | Records late containment when the stop-proxy action's first exact result arrives |
| Spool full, container run | Holds a new request up to 5 seconds, then refuses it with a retryable 503 | Reports the refusal count first on replay |
| Spool full, Docker-hosted Linux VM | Asks the guest to power down, keeps the stopped VM and removes its proxy; a Kubernetes VM is not covered | Receives the spooled decisions on reconnect |
| Reconnect | Replays its decision spool; a deadline is not extended | Verifies the runner's claim, owner, revocation and run binding, then commits audit rows and receipts together |
| Exit receipt refused 8 times in a row | Nothing | Parks the receipt and audits `runner.exit.park`; see [A parked exit receipt](#a-parked-exit-receipt) |
| An operator runs `wardyn-runnerd contain` | Stops the run's proxy on its next pass and drops every later lease for it; see [Break-glass](#break-glass-contain-a-run-on-its-runner-host) | Records `runner.local_contain.record` from the next STATE page and refuses the run's revive |
| Runner revoked | Latches the revocation and refuses further work | Settles the runner's open and deferred actions |

Runner lifecycle state and decision spools live under the runner state directory with private permissions. Only the proxy receives its run's spool mount; the agent does not. A durable creation intent records the deterministic sandbox reference before provisioning so a failed create or restart can still contain a partially created proxy.

Each spool is bounded by 50,000 records and 32 MiB. Capacity is reserved before forwarding. For a container run, a full spool holds a new request for up to 5 seconds, then refuses it with a retryable 503 and counts it; a synthetic `egress.deny` with `rule_source: builtin:spool-full` reports the refusal count first on replay. At most 32 requests hold a reservation at once; the next one waits for room the same way. A request is refused only while the spool is full, not until that count is reported. A request whose reservation timed out behind others or whose client cancelled gets a 503 and is not counted as a dropped decision. Records and acknowledgements survive process restarts. Storage corruption refuses admission instead of resetting history.

Replay uses the runner's proof-of-possession stream, including after a run token expires. The organisation verifies the runner's current claim, owner, revocation state and run binding. It commits audit rows and replay receipts together, applying the same masking and sealing rules as other audit ingestion. A lost acknowledgement can replay safely. Scan summaries retain their separate `llm.scan.*` events.

Replay receipts hold metadata only and are erased with their run or runner. Audit retention does not remove receipts, and runner erasure does not erase audit history. A changed spool identity, sequence gap or conflicting record hash is refused.

The organisation stores an authenticated session's original run candidates and bounded STATE page observations. Page progress and observations commit together. Only a complete inventory can identify an omitted, unchanged original run; interrupted pages and newly created runs cannot imply loss. These internal records neither acknowledge audit history nor authorize execution. A fresh session replaces the preceding inventory records.

Each queued runner action is bound to the runner owner, the run's exact reference and execution generation, and for a proxy stop the exact loss it contains. The binding is written once and checked again when the runner reports the result; a result from another runner, run or identity is refused. Results are `success`, `deferred` or `refused`, and use the organisation's arrival time. A repeated identical result is acknowledged without a second effect; a changed one is refused. A deferred result keeps the run fenced. A `refused` result for a reference that is not the runner's own, or that names a container it cannot prove it created, means the runner changed nothing. A teardown the runner could not confirm is also reported `refused`, but it may already have been attempted: the runner keeps it as a `teardown_hold` for the run and retries it. A `refused` result closes the action without the reference and generation check, so it no longer fences the run, and it is audited `runner.action.refuse`. Actions queued before the `refused` result existed still fence their run but are never delivered or settled. Each reconnect delivers at most 100 actions, oldest first, and readiness waits until none remain open. A Mac runner with held runs reports READY only after each held run's end is retried, which can take up to about 80 seconds per held run. A database trigger refuses any change to the binding or to a written result. An organisation teardown issued while the runner is offline queues the matching action for its current run, and proxy-stop requirements found in a reconnect report commit with that report page. Revoking the runner settles its open and deferred actions in the same transaction that ends their runs KILLED; the rows are kept.

A queued action can name a run the organisation has no row for, such as an erased or restored-over run that a runner still reports. Such an asserted subject has no owner and no execution generation. It is contained by a kill and then a quarantine bound to the runner-reported run and reference; the runner's own generation travels only inside the quarantine proof, marked asserted. Its other runs reach READY as usual. A runner can have at most 100 asserted subjects, settled ones included; past that its inventory is held not-ready and `runner.inventory.hold` is audited. That row is written when the hold begins and again at most once an hour on a server while it lasts, and is the operator's signal. The hold lifts as settled subjects age out, 90 days after their quarantine succeeded, or at once when the operator revokes the runner and enrolls a new one. A deferred kill or quarantine continues in one successor action after each completed inventory. Nothing for an asserted subject is acknowledged or retired. Its local spool, output and exit are deleted by the runner 90 days after the quarantine, or at once when the runner is revoked, in either case after any call already in flight for the run finishes; the organisation deletes its action rows 90 days after the quarantine succeeded.

A replayed spool record or overflow summary the organisation refuses for good is acknowledged, so the runner moves its cursor or overflow mark past it. The organisation moves its own to the same place when the event says where it sits next in the run's stream, and keeps a `runner.event.refuse` row with the hash and size, and for an overflow summary that moved the mark, its count and total, not the egress decision. The run's retirement receipt therefore still matches the runner's spool. A runner's own replay always says where a record sits, because it reads and checks each record before sending it. An event from anything else whose place cannot be read moves nothing: no later record is refused because of it, and the runner's spool seals only if it holds that same place.

- Spool records have a version. A runner sends a record only to an organisation that stores its version. It holds a
  run whose backlog has a newer record, and that run's exit, until the organisation is upgraded, and stays ready
  meanwhile. Nothing is dropped.
- Before rolling the organisation back below 0.11.0-rc.13, end every runner-hosted run and keep its runner connected
  until the run's exit has reached the organisation; a runner sends a run's exit only after the run's whole backlog. A
  run still live when the organisation stops keeps writing version-3 rows, and its runner holds them, and the run's
  exit, until the organisation is upgraded again. Confirm the drain run by run: let each run end on its own and look
  for its `run.complete` row, which carries the exit's `exit_code` and `generation` (a failed run writes one too); for
  a run an operator already stopped there is no such row, so someone with database access looks for its
  `runner_execution_exits` row by `run_id` and `generation`. The runner's log warning `holding a run's audit replay`
  shows only a run held for a record the organisation cannot yet store, so a quiet log confirms nothing. A drain you
  cannot confirm this way is unconfirmed: put off the rollback, because it may lose the held rows, which stay on a
  runner's disk and never reach the organisation if it does not reconnect.
- A runner from a release before this one cannot read the newer records. Downgraded with any still on its disk, it
  does not come ready until it is upgraded again. Nothing is deleted. Drain a runner before you downgrade it (see
  the upgrade notes).

A retirement the runner keeps deferring is abandoned after 16 successor actions, with reason `deferred_exhausted`. Its open actions are settled `abandoned` and one `runner.retire` row is written with outcome `failure`. The runner never receives a retirement for that run, so it keeps the run's local spool, output and exit. Nothing on the runner ages them out, and revoking the runner does not delete them; those deletions apply only to asserted subjects. Registering the computer again moves them into `previous/<runner id>` in the state directory, and from there they are the operator's to remove.

Historical replay is accepted for a run that is `RUNNING` or in any terminal state, not only a killed one, and records audit history only. It cannot revive the run, renew credentials, update the activity clock or grant authority. Audit events use the organisation arrival time; the runner's timestamp appears as `observed_at` with `spooled: true` and `evidence_source: runner_asserted`.

Org execution identity is stored separately in `runner_executions`; immutable
`runner_execution_exits` receipts bind each accepted exit to its generation.
Generation issuance
and terminal teardown share the existing per-run operation lock. An incomplete
accepted tail blocks the next generation; a completed old receipt is a no-op.
The org binds the expected execution handle from its correlated command result
or explicit reconciliation, never from the first exit event.

Exit delivery first commits an immutable pending receipt. This ACK does not bind
the reported execution handle or finish the run. The org independently recovers
the generation's durable command result, then a background worker commits the
matching terminal transition and audit. Pending receipts and incomplete cleanup
block another generation. The worker retries shared terminal effects after
restart; checked stream callbacks never wait for same-peer teardown RPCs.

The worker runs every 5 seconds, but a receipt that failed waits its own delay
before its next try: 5 seconds, doubling to a 5-minute cap. An identical error
is logged once per such interval, with `repeated` counting the lines left out.
A restart retries every pending receipt at once. A receipt the organisation
refuses as a foreign, stale or incomplete incarnation on 8 tries in a row
(about ten minutes) is parked: the
row is kept with `parked_at` set, a `runner.exit.park` audit row records the
tries and the error, and the worker no longer retries it. `wardyn doctor` on
the runner's computer reports it as a failed `runner-exits` stage, as long as
the organisation still shows that runner to its owner. It does not for a
revoked runner: doctor then skips the stage and says so, and only an
administrator can read the `runner.exit.park` audit rows.

## A parked exit receipt

A parked receipt is never completed, so the organisation refuses every later
generation of its run: the run cannot be started or given a new incarnation
on any runner, and it keeps the state the organisation last recorded.

To release the run:

1. Read the run's `runner.exit.park` audit row, and check that the refusal it
   names is permanent: the runner was revoked, or the run moved on.
2. Stop anything of that run still running on the runner by hand, and settle
   the run's state if it needs settling: releasing the receipt runs none of its
   terminal effects (the transition if the exit was never accepted, the
   sandbox teardown).
3. As the database owner, mark the receipt complete:

   ```sql
   UPDATE runner_execution_exits SET tail_complete = true
    WHERE run_id = '<run id>' AND parked_at IS NOT NULL;
   ```

The receipt stays, still marked parked, for the record. A later generation
of the run can start, and `wardyn doctor` no longer counts it.

The runner retries failed containment on every pass of its 1-second loop, with
no added backoff, until it holds. A run whose replay to the organisation fails
waits its own delay, 5 seconds doubling to 5 minutes, and never holds up the
other runs' replay. The `runner containment will retry` error and the replay
loop's warnings are logged like the exit sweep's: an identical line once per
interval, 5 seconds growing to 5 minutes, with a `repeated` count.

Live activity uses a separate, bounded per-run marker under the proxy-only state
mount. Admission captures a fresh connection epoch; reconnect invalidates it.
Only a new admitted decision from the current epoch may send an unbuffered
activity signal. Historical spool replay and retained old markers cannot renew
the idle clock, mint credentials, or revive a run.

Reconnect STATE cannot restore credentials or lifecycle state. The org rejects
stale execution assertions and missing live sandboxes before READY. A fresh
connection drop alone has no teardown effect; a token lapse that the run's proxy cannot recover
from enters the existing kept-loss path, including for headless local runs. Missing or omitted
already-kept sandboxes do not create a permanent reconnect loop, while pending
containment actions continue to block admission independently.

A kept outage sandbox whose proxy remains up requires a durable stop-proxy action
before the next STATE/READY. Only that action's first exact successful result can
record late containment, in the same transaction as its acknowledgment. The
proof binds the owner, runner, reference, lost timestamp and issued execution
generation; a pre-execution sandbox instead requires that no execution has yet
been issued. The queued proof stays immutable, and another incarnation remains
fenced until settlement. The audit records organisation arrival time and labels
the runner's observed time as asserted evidence. It never restores credentials.
A lost or ended run's GitHub installation tokens that the organisation kept sealed are handed back to GitHub by the
revoke's background worker, so a revived run mints new ones.

A run contained this way, by a settled `end` or `stop_proxy`, comes back only
through a revive. Its runner refuses the run a lease until a `recover_containment`
clears its containment marker. The first revive re-checks the run's owner and
policy, then queues that action and answers `409` `revive_containment_recovering`.
Its proof is the marker the runner last reported, used only when the
organisation's own records match every field. The runner applies it on its next
fresh session, and the next revive leases the run. Only a runner connected to the
replica that took the revive is reconnected at once; one on another replica, or
offline, applies it when it next connects, and restarting the runner brings that
forward. A recovery the runner defers, because a call on the run was still in
flight, is asked again by the next revive. A run that was killed or
quarantined, a run held pending a node record, and a runner-side record kept only
for containment are never recovered.

## Break-glass: contain a run on its runner host

Use it when a run must lose its network now and the organisation cannot be reached to kill it. On the runner host, as
the user serve runs as:

```sh
wardyn-runnerd contain --run <run-id>      # repeat --run for more runs
wardyn-runnerd contain --all               # every run on this runner
```

On a Kubernetes runner, run the same command in the runnerd pod (`kubectl exec`).

- The running serve stops each run's proxy on its next pass, the same stop a lapsed lease gets, and drops every later
  lease for the run without ending its session.
- `contain` waits up to `--wait` (default 60 seconds) for serve's receipt. Exit 0 means every proxy is confirmed
  stopped, 3 that one is not yet (each run is printed with why), 5 that no receipt came.
- Serve records the runs a request targets as `<id>.applied` in the same inbox before it latches them, and keeps it
  until the request is removed and the receipt written, so a restart in between latches and answers for those runs.
- Exit 4 means serve is not running: the latch is applied when serve next starts, before it connects, and nothing is
  stopped now. To stop the proxies now, run `docker stop wardyn-proxy-<run-id>` on Docker (the run's network is
  internal with no gateway); on a Kubernetes runner whose runnerd pod is down, `kubectl delete pod
  wardyn-proxy-<run-id>`, which also removes the agent pod it owns.
- The runner reports the latch in the STATE page of its next fresh session, before READY. The organisation records
  `runner.local_contain.record`, refuses the run's revive with `revive_local_contained` and its recovery, and the run
  is lost when its token lapses.
- A run that has its first lease but no sandbox yet is not in the runner's record: `--run` answers `unknown` for it,
  `--all` skips it, and its sandbox is still created. Contain it again once it has one.
- `contain` does not end the run and does not refuse new runs; nothing clears it but ending the run. To stop new
  work, stop serve or revoke the runner.

## Schema

| Migration | Adds |
|---|---|
| `0147_runner_spool_cursors` | Metadata-only spool receipts, with run and runner erasure cascades |
| `0148_runner_executions` | `runner_executions` and the immutable `runner_execution_exits` receipts |
| `0149_runner_inventories` | A session's original run candidates and STATE page observations |
| `0150_runner_action_binding` | The owner, reference, generation and loss binding of each queued action |
| `0155_runner_asserted_subjects` | Queued actions that name a run the organisation has no row for |
| `0175_runner_action_refused` | The `refused` action result |
| `0232_runner_exit_parked` | `parked_at` on exit receipts |
| `0425_revocation_outage` | `run_local_containment`, a run a local operator contained on its runner, as reported; and `run_github_token_seals` |
