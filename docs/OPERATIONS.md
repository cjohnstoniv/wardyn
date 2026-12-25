# Operating Wardyn

Backup, upgrade, rotation, monitoring, and the scaling constraint — the questions
that arrive after the stack is up.

Backup, restore, upgrade, key rotation, audit retention, erasure, the corporate network and high availability, for a stack that is already up. A first install starts at [README.md](../README.md) or [TRY-IT.md](TRY-IT.md); a second person on an existing install is "[Second user, same host](#second-user-same-host)".

The sections are written against the Compose stack ([`deploy/compose/`](../deploy/compose/)). The Helm chart (`deploy/helm/wardyn`, [`k8s.enabled`](../deploy/helm/wardyn/README.md)) runs its own [Kubernetes runner substrate](operations/kubernetes-known-gaps.md); its backup, restore, upgrade and key commands are in [Kubernetes: day-2](#kubernetes-day-2). "[Multi-user: who can change what](operations/who-gets-in.md#multi-user-who-can-change-what)" and "[High availability](#high-availability)" apply to both.

<details>
<summary>Table of contents</summary>

- [State stores](#state-stores)
- [The audit log: integrity, retention, erasure and leavers](#the-audit-log-integrity-retention-erasure-and-leavers)
- [Monitoring](operations/monitoring.md#monitoring)
- [Approval notifications](#approval-notifications)
- [Multi-user: who can change what](operations/who-gets-in.md#multi-user-who-can-change-what)
- [Run lifetime: lease, extend, revive, ends](operations/run-lifetime.md#run-lifetime-lease-extend-revive-ends)
- [Exercising member mode as an admin](operations/member-mode.md#exercising-member-mode-as-an-admin)
- [The policy a run got](#the-policy-a-run-got)
- [Second user, same host](#second-user-same-host)
- [Run templates](#run-templates)
- [Harness images](#harness-images)
- [Workspaces: three tiers](#workspaces-three-tiers)
- [Integrations](operations/integrations.md#integrations)
- [Network: upstream proxy and egress redirects](#network-upstream-proxy-and-egress-redirects)
- [AWS sign-in per person and starting runs](#aws-sign-in-per-person-and-starting-runs)
- [Model providers: changes, the internal gateway and a local server](#model-providers-changes-the-internal-gateway-and-a-local-server)
- [Site config: artifact overrides, probes and directory autocomplete](#site-config-artifact-overrides-probes-and-directory-autocomplete)
- [Toolchain, build images and recommended builds](operations/build-images.md)
- [Kernel sensor in a VM guest](operations/vm-guest-sensor.md)
- [Secrets from files, age-key rotation and external key stores](operations/secrets-and-keys.md)
- [Renamed in 0.8](#renamed-in-08)
- [Upgrades](#upgrades)
- [Kubernetes: day-2](#kubernetes-day-2)
- [Member drives, team drives and user drives on Kubernetes](#member-drives-team-drives-and-user-drives-on-kubernetes)
- [High availability](#high-availability)
- [Kubernetes: known gaps](operations/kubernetes-known-gaps.md#kubernetes-known-gaps)
- Task pages under [`docs/operations/`](operations/): [Managed laptops: client-mode runners](operations/hybrid-laptops.md), [Runner pools](operations/runner-pools.md#runner-pools-where-a-run-goes), [Launch presets](operations/launch-presets.md#launch-presets), [Console branding](operations/console-branding.md#console-branding), [The Wardyn boundary](operations/boundary.md#the-wardyn-boundary-the-outermost-layer-of-every-run), [Approval rules](operations/approval-rules.md#approval-rules-a-security-admins-rule-approves-a-service-identitys-held-call), [Unit admins](operations/unit-admins.md#unit-admins-governing-one-part-of-the-tree), [Platform tenancy](operations/platform-tenancy.md), [Model gateways and detectors](operations/model-gateways.md), [Delegation](operations/delegation.md), [Inbound federation](operations/inbound-federation.md), [Orchestrators](operations/orchestrators.md), [Many clusters](operations/many-clusters.md)
- [Workloads](operations/workloads.md): keep a run declared with `wardyn apply` or a WardynWorkload resource, bind a namespace, read its status, and the Argo CD health check.

</details>

## State stores

These stores hold recovery state. User drives add each person's files, and the
audit fallback holds events that have not reached Postgres. Losing their only
copy is permanent.

| Store | Where | Holds | If you lose it |
|---|---|---|---|
| Postgres | volume `<project>_postgres_data` | runs, approvals, workspaces, policies, encrypted secrets, the append-only audit log — and, under the default `pg` recording store, the PTY asciicasts too | everything |
| Recordings | volume `${WARDYN_NS:-wardyn}-recordings` (`WARDYN_RECORDING_DIR=/data/recordings`) | PTY asciicasts for Replay — **only with `WARDYN_RECORDING_STORE=fs`**; the shipped default (`pg`) keeps them in Postgres and leaves this volume empty | every session replay it holds; nothing reconstructs them |
| Age key | `WARDYN_AGE_KEY` in `deploy/compose/.env` | the age identity (hybrid post-quantum, or an older X25519 one) the `local` key-encryption key is derived from — the key that wraps every stored secret's data key | every secret in Postgres becomes undecryptable ciphertext |
| User drives | on a deployment that registered one, one object per drive per resolved home: each person's own home, a team drive's one group folder, and one folder per portal a team drive is allocated to. Each is a Docker volume, a PVC or a subdirectory of the share YOU mounted (`host_path`), named `wardyn-drive-<drive-id-hex>-<home>` on Docker and Kubernetes (`wardyn-drive-<drive-slug>-<home>` on a drive on the older `slug` naming scheme) and `<host_root>/<home>` on a `host_path` share, per backend in the Drives column of [Recovery set by deployment](#recovery-set-by-deployment); a person's disk drive is a disk image on the Mac it is kept on, in `macos-vm.noindex/drives/` ([Disk drives on Macs](#recovery-set-by-deployment)) | the files runs write at `/home/agent/drive`: each person's own, and the shared files of a team drive's group and portal folders. Postgres holds the drive rows and the allocations, never the bytes, so `pg_dump` never carried this | that personal and shared work; nothing reconstructs it |
| Audit fallback | `WARDYN_AUDIT_SPOOL` and its `.consumed` / `.quarantine` sidecars; Compose mounts their directory on `<project>_audit` | pending failed-Postgres writes, their replay cursor, and permanently refused events | audit events absent from the database backup |

- `postgres_data`, `registry_data` and `audit` carry no explicit `name:` in
  [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml), so Docker prefixes them with the compose
  project — `compose_postgres_data` by default (the name comes from the
  `deploy/compose` directory; `docker compose config | grep '^name:'`).
- Only `recordings` is explicitly named (`${WARDYN_NS:-wardyn}-recordings`), because the docker runner mounts that same
  volume into agent containers BY NAME.
- Reach for the unprefixed form and `docker
  volume inspect postgres_data` reports no such volume — a volume-level backup that
  ignores that error archives nothing.
- Back Postgres up with `pg_dump` (below), not at the volume layer.

> [!IMPORTANT]
> **A user-drive volume is not part of the compose project.**

- `wardyn-drive-*` volumes, and `wardyn-portal-*` ones (a portal's folder on a team drive), are created by the runner
  through the Docker API, not declared in
  [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml), so `docker compose down -v` — and `make
  reset`, which runs it — leaves every one of them in place.
- That is deliberate: a stack teardown must not delete a person's files.
- It is also why a backup that walks the compose volumes misses them entirely; list them with `docker volume ls
  --filter label=wardyn.managed=true`.

- The optional audit **file sink** (`WARDYN_AUDIT_SINKS`, [ENV.md](ENV.md)) is a forwarding copy for a SIEM.
- The Compose `audit` volume also holds the **fallback spool**, whose pending events are not yet in Postgres, so the
  volume is not disposable derived data.
- Preserve that recovery state as described below.
- Ground truth (`tetragon_export`) and the rotator's `groundtruth_token` are transient — regenerated on start.

### Run output

- wardynd keeps the last `WARDYN_RUN_OUTPUT_TAIL_BYTES` (default 64 KiB, between
  1 KiB and 1 MiB) of every non-interactive run's combined stdout/stderr, in
  memory while the run lives and in Postgres once it ends.
  - So a caller can read the end of a headless run, during it and after a restart, with
    `GET /api/v1/runs/{id}/output?tail=<bytes>` — the run's owner or an admin.
  - Anyone else gets the same `404` as `GET /runs/{id}`.
- An interactive run keeps no output of its own (its terminal is the recording's), only the pane snapshot
  below when Wardyn stops it gracefully.
- The managed-harness sign-in run keeps nothing at all, because its output is a live credential, and a read of it
  answers `409 run_output_interactive` like any interactive run.
- A sign-in whose browser tab was lost is found with `GET /api/v1/runs/{id}/sign-in` or
  `wardyn run sign-in <run-id>` (below).

- **Which source a run's output comes from.**
  - The runner that served the run decides, never this deployment's own runner.
  - A run on a runner that keeps a tail reads `source: "stdout"`: Docker, on a laptop or on this deployment, and from
    0.11.0-rc.12 Kubernetes, recorded or not.
  - A recorded run on a Kubernetes runner older than 0.11.0-rc.12, this deployment's or an organisation's, reads
    `source: "recording"`: that runner keeps no stdout under the session recorder.
  - A recorded run whose stdout ends `incomplete` reads `source: "recording"` once a recording that begins with all
    of it and goes on fills the row.
  - A run whose policy sets [`recording_output: recording-only`](POLICIES.md#recording_output) reads `source: "recording"` on any runner that takes it.
  - A run not recorded (`not_recorded` set) reads its tail, unless a runner older than per-run recording
    records anyway.
  - When the run's own runner's capabilities cannot be obtained, through this replica or the replica that holds its session
    (offline, or no replica can reach it), this deployment's runner
    answers, as it does for its own runs.
  - A pooled run asks the substrate its pool named.
  - With several substrates and no pool, the substrate the run's class lands on answers, and once the sandbox exists
    the substrate that holds it.
  - From 0.11.0-rc.12, turning on a recording store (`WARDYN_RECORDING_STORE`) no longer moves this deployment's
    Kubernetes runs' output to `recording`.
- **Recording-on Kubernetes output.**
  - **The Helm chart's default records nothing** until you set `env.WARDYN_RECORDING_STORE=pg` or turn on `persistence`; `wardyn setup status` shows it in the "Session recording" row.
  - The session recorder copies what it records to the agent container's log, as its stdout. The runner asks with `WARDYN_REC_STDOUT=1`; the copy opens with `wardyn-rec: terminal output follows`, which Wardyn drops.
  - That output is masked, streamed and kept as a Docker run's is, for the same readers. The run's recording replay keeps its own rule (the owner or an operator).
  - The copy sits unmasked in the container's log on its node until the pod is deleted, as an unrecorded run's output does. The unmasked cast is already in the pod beside it.
  - Anyone with `pods/log` on the namespace can read the copy, not only `pods/exec`. A cluster log collector may ship it off the node and keep it after the pod is deleted. Before 0.11.0-rc.12 a recorded run's terminal output was in neither place.
  - An agent image older than 0.11.0-rc.12 makes no copy: its recorded run keeps empty, `incomplete` output until its recording fills it.
  - A policy's [`recording_output: recording-only`](POLICIES.md#recording_output) makes no copy: the runner sends `WARDYN_REC_STDOUT=0` and `-recording-only`, and the output is read from the recording.
  - Two kinds of image keep an older `wardyn-rec`: one pinned in `WARDYN_AGENT_IMAGES`, and a registered pre-wrapped image built `FROM` an older agent-base, which carries its own `wardyn-rec` until it is rebuilt.
  - A run started before the upgrade whose recording recovery is still pending gets an output gap after it, because the server reads the runner's current capability.
  - The bullets below apply to a runner that reports no stdout.
  - With output persistence and recording enabled, terminal noninteractive runs recover the available asciicast output
    payloads into a masked tail with `source: "recording"`.
  - Numbered parts are joined in order; input events and attach-session casts are excluded.
  - `incomplete` is always true: recorder delivery is best effort and has no verified end marker.
  - Missing, invalid or uncovered recordings yield `capture_gap`.
  - The run's owner or an operator may read these rows, including gaps; a foreign security admin gets the same
    refusal as if no recording output existed.
  - A stored row remains available under that gate if recording is later disabled.
- **Recording recovery has a fixed budget.**
  - A successful eligible upload queues recovery durably before its receipt.
  - Terminal finalization and authorized reads can attempt it; the elected leader retries pending work immediately on
    startup and every minute.
  - Each source read has a ten-second budget, and a leader pass shares ten seconds across a page of at most 200 runs.
  - Decoded output is masked in bounded 512 KiB batches before tail truncation; every batch still refreshes the shared
    registry.
  - A valid large joined recording can time out on every attempt because each retry reads from the beginning.
  - A timeout keeps the work pending and preserves any earlier final row; it does not certify an empty or complete
    capture.
  - In a leader pass a read that outlives its budget is that run's outcome alone: it is logged with the run id, and
    the pass still counts as a success for the `run_output` sweep's health.
  - A recording that cannot be read holds back no other run: the pass reads the rest of its page.
  - A recording store that fails, or a database call that does not answer in time, is still the pass's error, except
    for a run whose recording could not be read on a try made 30 minutes or more after it ended: that is the run's
    outcome alone, logged with the run id.
  - An unfinished claim permits takeover after five minutes, and selection favors never-claimed work, then the oldest
    claim, so one slow cast yields later passes to other runs.
  - This bounds work, not delivery latency or backlog capacity: sustained load can exceed what the leader recovers
    before `api.RunSecretGrace` removes the run's masking manifest.
  - Lost coverage refuses further source reads and yields a gap unless a better row already exists; expired output
    retention retires the obligation without recreating output.
  - Keep the original recording when it is needed under its own retention policy; a durable recovery obligation does
    not guarantee a derived output row.
- **Persistent output.**
  - Direct stdout lives outside the recording store and works with `WARDYN_RECORDING_STORE=off`.
  - With `WARDYN_RUN_OUTPUT_PERSIST` on (the default) the final tail of each run is written, masked, to the
    `run_outputs` table when the run ends. A complete capture can later replace an incomplete one, as described below.
  - So it **is in Postgres and in its backups** for `WARDYN_RUN_OUTPUT_RETENTION_DAYS` (default `30`; `0` keeps it
    forever) and any replica serves it, with or without a restart.
  - A sweep every minute on the elected leader deletes rows past the window, and a run whose output was erased (below)
    answers `404 run_output_erased`.
  - A deployment that turned recordings off so terminals are not kept should decide on these two settings too.
- **The window is counted from when a row was written.**
  - The sweep deletes a row `WARDYN_RUN_OUTPUT_RETENTION_DAYS` after its `captured_at`.
  - Direct stdout is written as the run is finalized, which starts its window unless a later row replaces it.
  - A row that replaces an earlier one (an incomplete stdout row or a stdout gap) gets its own `captured_at`, and its
    window counts from that time, so it can outlive the run's end by more than the window.
  - A recording-derived row is written when its recovery commits.
  - No recovery commits for a run that ended longer ago than the window, but one that commits inside it is then kept
    for a full window of its own.
  - So such a row can outlive the run's end by more than the window.
  - For a row that holds output the excess is small in normal operation.
  - A row recovered from live output a stopped server left is written at its recovery, which can be any time inside the window.
  - Recovering bytes needs the run's masking manifest, which the run-secret sweep removes about an hour after the
    run's last change (`api.RunSecretGrace`, checked every 15 minutes).
  - A `capture_gap` row is either an empty placeholder or holds masked chunk bytes: a gone replica's, or the finaliser's
    own recovered chunks.
  - It can be written later, by an authorized read anywhere in the window when the run has no row yet, and is then
    kept for a full window from that read.
- **Another replica's live tail.** With persistence on, a replica that holds no
  tail for a live run answers the read from `run_output_chunks`, where the
  dispatching replica keeps what its masker has passed (`complete` is false).
- **One finalisation for every way a run ends.**
  - Completion, failure, a kill, an idle stop, a lease end, a probe reclaim, boot reconciliation and a failed dispatch
    all end in the same step:
    1. wait up to 5 seconds for the runner's copy of the output to reach its end (the process exiting is not the end
       of its output),
    2. release the bytes the masker was holding back as a possible secret prefix, seal the tail, and write the row.
  - A byte that arrives after that is dropped.
  - The row says what it is: `complete` is true only for a final capture, `incomplete` when the wait ran out, a copy
    failed or a byte was dropped. A complete final row later replaces an incomplete one of the same mask scope, such as the launching replica's partial copy after another replica took the run over, so a read that returned `incomplete` can return the complete row later; the replacement is audited as `run.output.finalize` with `replaced_incomplete`.
  - And `capture_gap` when this process held no tail (for example a run adopted after a restart) and could not read the
    output back from the substrate.
  - A gap may keep masked partial stdout chunks that had already reached Postgres.
  - A write that fails is retried with capped backoff, the bytes held in memory, and audited as `run.output.finalize`;
    a clean capture writes no audit row.
- **A pane snapshot for an interactive run Wardyn stops.**
  - When Wardyn itself stops an interactive run's sandbox into STOPPED (the idle stop, the `WARDYN_RUN_MAX_AGE` stop,
    or a lease end), it first revokes the run's credentials,
    - then reads the whole scrollback of the run's `wardyn` tmux session as plain text
      (`tmux capture-pane -p -J -S -`, no escape sequences),
    - keeps the last `WARDYN_RUN_OUTPUT_TAIL_BYTES` of it, masked the way a recording is,
    - and stores it as a `source: "pane_snapshot"` row.
  - It is bounded to 3 seconds: a pane that never finishes, a sandbox with no tmux or no session, or a failed read
    leaves no row and the stop goes on.
  - Wardyn records the outcome and byte count as `run.output.snapshot`, without the pane text. If another writer has
    already stored the final output, Wardyn leaves it in place and skips this audit entry.
  - A kill, a failed or reconciled run, and a deployment with persistence off take none.
  - **The pane is text the sandbox controls:** the sandbox runs as the tmux server's user and can make the pane, or
    `tmux` itself, print anything, so the snapshot shows what the sandbox chose to show.
  - It is stored as bytes and meant to be shown as plain text, never interpreted.
  - A snapshot is a person's last terminal screen, so it is read on the recording's rule: the run's owner or a super
    admin gets it.
  - A security admin gets `409 run_output_interactive`, the answer for a run with no snapshot, and the refusal is
    audited.
- **An interactive run with no snapshot.**
  - It answers `409 run_output_interactive`, and the sentence says what this run kept.
  - With recording on, it points at the run's recording.
  - With recording off (`components.recording` reads `none` on a signed-in `/healthz`), it says nothing was kept from this
    session, and for a kill, a failure or a reconcile, that the session did not end through a Wardyn stop.
  - A security admin always gets the recording-on sentence, so it never tells them whether a snapshot exists.
- **From the CLI.**
  - `wardyn run output <run-id> [--tail N] [--json] [--raw]` reads the same endpoint, so a person without console
    access can read a run's kept output.
  - Piped, it writes the bytes exactly as returned, with no added newline.
  - On a terminal it prints ESC and other control characters as escapes (such as `\x1b`) unless `--raw` is given, and
    always for a `pane_snapshot`, because a run controls this text.
  - A one-line note on stderr says when the row is truncated, incomplete, a capture gap, a pane snapshot, or masked
    against global secrets only; a refusal exits non-zero and names its `run_output_*` reason.
- **A waiting sign-in.**
  - `GET /api/v1/runs/{id}/sign-in` (and `wardyn run sign-in <run-id>`, which reads it once) answers whether a running
    AWS sign-in is waiting for its device-code approval, with the verification link and code of its latest attempt.
  - Only the run's owner may read it.
  - One command in the sandbox, bounded to the snapshot's 3 seconds and to 64 KiB, first checks that an
    `aws sso login` process is running there and only then reads the sign-in pane with the snapshot's capture.
  - It keeps nothing: no pane text or code is logged, stored or audited.
  - `waiting` takes both: a running sign-in process and a current code on the pane.
  - So a retry run by hand in the pane's shell that expired, failed or was interrupted answers `not_waiting`, although
    nothing on the pane says it ended.
  - So does an attempt followed by its completion or failure line, and a run whose capture is already audited
    (`harness.credential.capture` on this run).
  - The code is still read from the pane.
  - For the few seconds between a new retry starting and printing its own code, a read can show the code of a hand-run
    retry that died before it, and the next read corrects it.
  - A read that times out, overflows or fails answers `503 run_sign_in_unreadable`.
  - Closing the sign-in dialog on purpose still kills the run; only a lost tab leaves it waiting.
- **A restart.**
  - A run that was live across a wardynd restart, or that another replica adopted, has its output read back from the
    substrate when that is possible and safe.
  - And it ends with a `capture_gap` row when it is not.
  - wardynd never re-runs the agent to get it.
  - The two substrates differ:
    - **Kubernetes** with recordings off keeps the agent container's log for as long as the pod lives.
      - So the new process re-reads it from its first byte into a fresh tail, and a run adopted while still running
        resumes following it.
      - The run keeps all of its output: before the restart, during the handoff and after.
      - With recordings on the terminal path reads the available recording instead, under the same masking-coverage
        requirement.
    - **Docker** keeps a log only for an exec-less agent (a krun microVM), which is re-read the same way.
      - An exec agent's terminal is a hijacked stream that dockerd does not log and that cannot be re-attached after
        the process that held it died, so the run ends with a `capture_gap` row.
  - A sandbox that is already gone, and a runner that cannot read output back, also give a `capture_gap` row.
  - A runner that already discarded the start of the output gives the rest: the row opens with a line naming the missing bytes and is incomplete.
  - **A run with no complete masking manifest gets a capture gap, and nothing is read.**
    - That is every run with no manifest (a run dispatched before 0.8.6, including runs that are alive across the
      upgrade) and any whose manifest is incomplete.
    - The log holds the secrets the run was dispatched with, and a process that cannot prove its masking registry
      holds them would persist them verbatim.
    - The check is made before the substrate is touched, by any replica, without the watcher lease.
    - A recovery that loses its coverage part-way ends as a capture gap too, so a recovered row is never masked by the
      process-wide corpus alone.
  - **The read is bounded** to 10 seconds, inside the finalisation's own timeout and after the credential revoke
    cascade.
    - So a sandbox that writes an endless log cannot delay boot or a run's teardown: the row is written `incomplete`,
      with what was read.
  - The sweep every minute resolves a terminal run's pending row, once its claim is five minutes old, the same way: by
    recovery under the same rules, or to a `capture_gap` row.
    - A pending row that waits on the run's recording ends as a `capture_gap` row when the recording was erased, or
      when one try made 30 minutes or more after the run ended runs over its 10-second read budget or cannot read the
      recording. A later read of the recording that succeeds replaces that row; when the row holds the run's stdout,
      only a read with bytes does.
  - Recording uploads commit their recovery obligation before a successful receipt.
    - A restarted leader immediately checks a bounded page of terminal work, then retries every minute; an abandoned
      claim is available after five minutes.
    - Source reads, decoding and masking happen outside output transactions.
    - The final write checks the exact claim and upload generation, erasure fences, masking manifest and output
      retention deadline.
    - Final stdout and pane rows are preserved.
    - A later committed upload can improve a recording result even when `complete` is already true; that flag
      describes the capture attempt.
  - The recording commit and recovery-obligation commit use separate stores.
    - A crash between them leaves a committed recording without a successful receipt or queued recovery.
    - An authorized terminal missing/gap output read repairs that window, with a five-minute cooldown.
    - A failed obligation commit is the same window: the upload answers `500` although the recording is stored, and
      the recorder does not retry its final upload.
    - The receipt never waits on the runner.
    - When the runner's capabilities cannot be read at upload time, the stored recording is acknowledged and that
      upload queues nothing.
    - Terminal finalization asks the runner again, and the same read repairs an upload that arrived after the run
      ended.
    - Transient source failures leave durable pending work; no recovery is possible once masking coverage or output
      retention has expired.
  - Runs that finished before the upgrade have no row and read `409 run_output_not_kept`.
- **Settings.**
  - `WARDYN_EXEC_OUTPUT_TAIL=off` collects nothing and refuses stored rows too (`409 run_output_off`); the sweeper
    still deletes them.
  - `WARDYN_RUN_OUTPUT_PERSIST=off` keeps the tail in memory only, expired `WARDYN_EXEC_OUTPUT_TAIL_TTL` (default
    `24h`) after the run's last output, writes nothing to Postgres, and still serves rows stored earlier until the
    sweeper deletes them.
  - The sweep is the `run_output` row of [monitoring](operations/monitoring.md).
- **Storage.** About `WARDYN_RUN_OUTPUT_TAIL_BYTES` × (runs per day) × retention
  days at most: 2,000 runs a day at the default size and 30 days is about
  3.7 GiB of table, before indexes.
- **Retained tail memory.**
  - With persistence on, a tail is held from a run's first output until its row commits, never expired by the TTL.
  - So the retained ring storage is at most (live and kept non-interactive runs) × `WARDYN_RUN_OUTPUT_TAIL_BYTES`:
    500 runs at 1 MiB is about 500 MiB.
  - With persistence off a tail is held until `WARDYN_EXEC_OUTPUT_TAIL_TTL` after its last output, finished runs
    included.
  - So the retained ring storage is at most (runs that printed within the TTL) × the tail size: 2,000 runs a day at
    1 MiB is about 2 GiB.
  - Size the variable against the mode you run.
  - This is the ring only, not the whole footprint of a capture.
- **Buffers on top of the ring, per live capture.**
  - Each run being captured also owns a masking queue that holds up to 512 KiB of output the masker has not yet
    taken,
    - plus the batch being masked, which can be as large again
    - (two buffers alternate, one filling while the other is masked).
  - They are held only while output is arriving and are released when the queue drains,
    - but a run printing faster than the masker keeps up with can hold about 1 MiB in them whatever the tail size is,
    - which at the default 64 KiB tail is many times the ring.
  - With persistence on, a run also queues up to 256 KiB for the database, plus the batch being written, which can be
    as large again.
  - It grows toward that only while writes to Postgres are failing or slow.
  - Add these to the formula for the number of runs printing at once.
- **It can hold secrets, like any log.**
  - Values already in Wardyn's masking registry (brokered credentials, `env_secret` grants) are masked as they are
    written, the same way a recording is.
  - Anything else a command prints — a token it read from a file, a secret a person pasted into the task — is kept
    verbatim and served to whoever may read the run.
  - And it is now persisted for the retention window.
  - A harness that prints a token it read from a file therefore keeps that token for the run's readers.
- **Erasure.**
  - `EraseRunOutputs` deletes a run's rows and writes a tombstone in one transaction (nothing at all if it fails).
  - Every write and read of a run's output checks the tombstone in its own transaction.
  - So no replica recreates or serves an erased run's output, and a replica still holding the run's tail in memory
    drops and zeroes it the next time it touches the run.
  - Bytes already in a database backup stay there until it ages out.
  - `DELETE /people/{principal}/credentials` erases credentials only and does not call it.
- **The off switch** is `WARDYN_EXEC_OUTPUT_TAIL=off`. Turning recordings off
  does not turn this off; a deployment that disables recordings so terminals are
  not kept should decide on this one too.
- **On Kubernetes** the tail is read from the agent container's log: `get` on
  `pods/log` in the runs namespace, which the chart's k8s-runner Role grants. A
  Role you write yourself (`k8s.rbac.create=false`) needs it too; without it the
  log read is refused, wardynd logs a warning, and the run's tail stays empty.

### Audit fallback recovery

- Keep the spool, `<spool>.consumed`, and `<spool>.quarantine` with the database
  backup as one recovery set.
- Quiesce work and stop wardynd while taking the
  database dump and copying its durable spool directory, so a drain cannot retire
  events between the two snapshots.
- Preserve ownership and restrictive file modes.
- The spool holds failed primary writes until replay succeeds; quarantine holds
  rejected events requiring manual triage.
- Neither is reconstructed from Postgres.

- Restore the matching files at `WARDYN_AUDIT_SPOOL` before wardynd starts.
- `NewAuditSpool` resumes from the valid `.consumed` cursor, restores the backlog
  and quarantine counters, and the drain retries pending events.
- At each start wardynd tries each quarantined line once more, in order. A line the store now takes is recorded and
  leaves the quarantine file, and the quarantine gauge falls with it; a line still refused stays. The pass runs
  once per start and nothing retries it sooner. If the store is unavailable, or a timeout, a deferred seal or a lock
  wait stops the pass, the remaining lines wait for the next start, and wardynd logs one warning with the counts, the
  reason and the class of the store's last refusal (never its text). Repeated deferrals at the same head can keep
  later rows waiting. A record over 64 MiB is copied back unread, and the warning counts it: recover it by hand (see
  the quarantine paragraph below).
- A missing or mismatched cursor restarts replay from
  the beginning and can duplicate events; replay is at-least-once.

> [!WARNING]
> The cursor identifies spool bytes, **not a database snapshot**: never pair a newer cursor
> with an older database dump, because it can skip events absent from that dump.

- Unmatched recovery sets need manual reconciliation.
- On ephemeral storage, preserve pending files **before** deleting the container
  or pod; once its directory is gone there is nothing to restore.
- If possible, recover Postgres and let the backlog drain first, while retaining quarantine.
- Use durable spool storage for repeatable backup/restore.

### Back them up

The items to collect on each deployment are listed in
[Recovery set by deployment](#recovery-set-by-deployment); the block below is the
Compose recipe.

```sh
# Name the installation first. A host can run several (scripts/ci-run.sh gives each
# its own COMPOSE_PROJECT_NAME and WARDYN_NS): set both as that installation was
# started, or leave both unset for the default one. Every command below then reaches
# that installation's containers and volumes only.
export COMPOSE_PROJECT_NAME WARDYN_NS
NS="${WARDYN_NS:-wardyn}"
# Run steps 0-7 as one script (save them as backup.sh, then bash backup.sh pg, or
# fs if deploy/compose/.env sets WARDYN_RECORDING_STORE=fs), not line by line: set -e stops it at the first failed command, so nothing after a
# failure runs. If it stops after step 0, start wardynd again once you know why.
set -eu
REC="${1:-}"
case "$REC" in pg|fs) ;; *) echo "STOP: give the recording store, pg or fs"; exit 1 ;; esac
# A step the script cannot do for you stops it until you type yes.
ask() { printf '%s? Type yes: ' "$1"; read -r a; [ "$a" = yes ] || { echo "STOP: not confirmed: $1"; exit 1; }; }
# Each attempt writes into a new directory of its own: mktemp -d creates it, or
# fails. A retry is a new run of the script, so a new directory, never an old
# one. The restore reads one such directory, and only once it is COMPLETE.
B=$(mktemp -d "$PWD/$NS-backup-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")
echo "$REC" > "$B/recording-store"

# 0. Quiesce active work, then stop the writer while taking the database
#    and audit-fallback backups as one recovery set.
docker compose -f deploy/compose/docker-compose.yaml stop wardynd

# 1. Postgres, through this project's postgres service
(cd "$B" && docker compose -f "$OLDPWD/deploy/compose/docker-compose.yaml" exec -T postgres pg_dump -U wardyn wardyn > "$NS-$(date +%F).sql" < /dev/null)

# 2. Recordings — ONLY under WARDYN_RECORDING_STORE=fs. With the default `pg`
#    store step 1 already captured them; this volume is empty.
#    (`recordings` is the ONE explicitly-named volume, $NS-recordings, so no
#     project prefix — see docker-compose.yaml; the inspect stops on a name
#     this host does not have)
if [ "$REC" = fs ]; then
  docker volume inspect "$NS-recordings" >/dev/null
  docker run --rm -v "$NS-recordings":/from -v "$B":/to alpine \
    tar czf "/to/$NS-recordings-$(date +%F).tar.gz" -C /from .
fi

# 3. The age key — copy WARDYN_AGE_KEY out of deploy/compose/.env into your
#    secret manager. A Postgres dump without it is unreadable ciphertext.
ask "WARDYN_AGE_KEY from deploy/compose/.env is in your secret manager"

# 4. User drives — back up each drive object, including shared team folders
#    and each portal's folder; step 1's dump does NOT contain
#    them.
#    Wardyn-managed Docker volumes tar out the same way as step 2:
vols=$(docker volume ls -q) &&
  { printf '%s\n' "$vols" | grep -E '^wardyn-(drive|portal)-' || [ "$?" = 1 ]; } > "$B/drives.found" ||
  { echo "STOP: the drive volumes could not be listed"; exit 1; }
#    A volume is copied when its wardyn.drive label is one of this
#    installation's drive ids, read from its postgres, which still runs, and
#    no other installation shares them, or when you answer yes for it below.
ids=$(docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -Atc \
  "SELECT id FROM user_drives" < /dev/null) || { echo "STOP: this installation's drives could not be read"; exit 1; }
#    A volume is this installation's only when its label is, as a whole, one
#    of those ids, and no other installation on the host shares them; every
#    other one is HELD and settled, one by one, before anything is copied.
#    Two installations share drive ids when one database was restored or
#    copied from the other's.
shared=no
if [ -s "$B/drives.found" ]; then
  printf "Does another Wardyn installation on this Docker host run from a copy of this database, or this one from a copy of its, or can you not tell? Type no, or yes: "
  read -r shared || shared=
  [ "$shared" = no ] || [ "$shared" = yes ] || { echo "STOP: not answered"; exit 1; }
fi
: > "$B/drives.list.tmp"
: > "$B/drives.held"
while IFS= read -r v <&3; do
  d=$(docker volume inspect --format '{{json (index .Labels "wardyn.drive")}}' "$v") ||
    { echo "STOP: $v could not be inspected"; exit 1; }
  own=
  case "$d" in
    \"????????-????-????-????-????????????\")
      u=${d#\"}; u=${u%\"}
      for i in $ids; do [ "$i" != "$u" ] || own=1; done ;;
  esac
  if [ -n "$own" ] && [ "$shared" = no ]; then echo "$v" >> "$B/drives.list.tmp"; else echo "$v" >> "$B/drives.held"; fi
done 3< "$B/drives.found"
while IFS= read -r v <&3; do
  h=$(docker volume inspect --format '{{json (index .Labels "wardyn.home")}}' "$v") ||
    { echo "STOP: $v could not be inspected"; exit 1; }
  printf "HELD: %s (home %s) is not shown to be this installation's. Is it? Type yes, no if it is another installation's, or retired if its drive was deleted here: " "$v" "$h"
  read -r a || a=
  case "$a" in
    yes) echo "$v" >> "$B/drives.list.tmp" ;;
    no) echo "$v" >> "$B/drives.elsewhere" ;;
    retired) echo "$v" >> "$B/drives.retired" ;;
    *) echo "STOP: $v is not settled: find which installation it belongs to, then run again"; exit 1 ;;
  esac
done 3< "$B/drives.held"
mv "$B/drives.list.tmp" "$B/drives.list"
#    A label record is usable when it holds exactly one wardyn.drive line,
#    whose whole value is one drive id, exactly one wardyn.home line, which is
#    not empty, and the wardyn.managed=true line. usable prints that drive id.
usable() {
  [ "$(grep -c '^wardyn\.drive=' "$1" 2>/dev/null)" = 1 ] && [ "$(grep -c '^wardyn\.home=' "$1")" = 1 ] &&
    grep -q '^wardyn\.home=.' "$1" && grep -qxF 'wardyn.managed=true' "$1" &&
    sed -n 's/^wardyn\.drive=//p' "$1" | grep -xE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'
}
while IFS= read -r v <&3; do
  docker run --rm -v "$v":/from -v "$B":/to alpine \
    tar czf "/to/$v.tar.gz" -C /from . &&
  docker volume inspect --format \
    '{{range $k, $val := .Labels}}{{$k}}={{$val}}{{println}}{{end}}' \
    "$v" > "$B/$v.labels.tmp" ||
  { echo "STOP: $v is not backed up with its labels"; exit 1; }
  n=$(docker volume inspect --format '{{len .Labels}}' "$v")
  u=$(usable "$B/$v.labels.tmp") || u=
  own=
  for i in $ids; do [ "$i" != "$u" ] || own=1; done
  # docker ends the record with one empty line of its own, so it is n+1 lines long.
  if [ "$(wc -l < "$B/$v.labels.tmp")" -eq "$((n + 1))" ] && [ -n "$own" ]; then
    mv "$B/$v.labels.tmp" "$B/$v.labels"
  else
    mv "$B/$v.labels.tmp" "$B/$v.unresolved"
    echo "UNRESOLVED: $v has no usable drive, home and managed labels for one of this installation's drives, or one line per label cannot hold it: see below"
  fi
done 3< "$B/drives.list"
if [ -f "$B/drives.retired" ]; then
  mkdir -p "$B/retired"
  while IFS= read -r v <&3; do
    docker run --rm -v "$v":/from -v "$B/retired":/to alpine \
      tar czf "/to/$v.tar.gz" -C /from . || { echo "STOP: retired $v is not backed up"; exit 1; }
  done 3< "$B/drives.retired"
fi
#    A STOP line ends the script, and the attempt stays incomplete: fix the
#    cause and run the script again, which makes a new directory. drives.list names every drive volume the backup must
#    hold, and the restore works from it. Keep each .labels file with its
#    tarball. It is the volume's
#    ownership record and lists every label it had, one per line, so a record
#    with no wardyn.subject line comes from a volume that had none. A volume
#    whose label values span lines cannot be recorded that way and prints
#    UNRESOLVED too.
#    drives.found is every volume named wardyn-drive-* or wardyn-portal-* (a
#    portal's folder on a team drive), so a home created before
#    the drive label existed, or restored by hand without it, is asked about
#    too, and backed up when you answer yes. Such a volume prints UNRESOLVED:
#    its archive is kept, but nothing
#    in it says whose it is. The backup is not complete until you have
#    worked out each one's drive and owner from the drive list and the
#    allocations, and written that down beside it. The owner is a person, or,
#    for a t- (group) or p- (portal) home, the allocation sharing that folder.
#    Drive volumes carry no installation label, so a volume whose wardyn.drive
#    label is not exactly one of this installation's drive ids (another
#    installation's, a drive deleted here, one with no label or a malformed
#    one) is HELD, and the script asks about each before anything is copied.
#    A drive deleted here has nothing to restore into: answer retired, and
#    its volume is archived under retired/, which the restore leaves alone.
#    Keep or discard it under your own retention rules.
#    When another installation runs from a copy of this database, or you
#    cannot tell, every drive volume is held, its label included. Answer from
#    the volume names this installation itself reports, noted before you run
#    this script, since step 0 stops wardynd: for a person, the object name
#    the Drives page's Preview shows for their claims; for a group or
#    everyone grant, each member's Preview; for a portal, the object name
#    its allocation returns; for a volume older than drive labels, your own
#    record of whose it is.
#    yes backs it up here; with only this installation on the host every
#    held volume is its own. no records it in drives.elsewhere, to back up
#    with the installation it belongs to. A volume you cannot place stops the
#    backup until you know.
#    A `host_path` drive is a subtree of a share you already back up, and a PVC
#    is a snapshot per claim — see "User drives on Docker" and "User drives on
#    Kubernetes" for the per-substrate detail.

# 5. Snapshot/copy the audit-fallback directory, including its .consumed and
#    .quarantine sidecars (see "Audit fallback recovery"). On stock Compose
#    it is /data/audit on <project>_audit, not the unprefixed volume "audit".
ask "the audit-fallback directory and its sidecars are copied into $B"

# 6. Once both the database and fallback copies are complete:
docker compose -f deploy/compose/docker-compose.yaml start wardynd

# 7. Reaching this line means every step above succeeded. Mark the attempt
#    COMPLETE, the only kind the restore accepts, yourself, and only once step
#    5's copy is in "$B" and every UNRESOLVED volume is written up beside it.
echo "Steps 0-6 succeeded. When that is done: touch $B/COMPLETE"
```

### Restore them

Order matters, and it is not the backup order reversed — the block below is the
order. Two things it must not lose: the age key in place before wardynd ever
boots against the restored data, and Postgres as the ONLY thing running while the
dump loads.

```sh
# Name the installation first. A host can run several (scripts/ci-run.sh gives each
# its own COMPOSE_PROJECT_NAME and WARDYN_NS): set both as that installation was
# started, or leave both unset for the default one. Every command below then reaches
# that installation's containers and volumes only.
export COMPOSE_PROJECT_NAME WARDYN_NS
NS="${WARDYN_NS:-wardyn}"
# Run steps 0-6 as one script too (bash restore.sh <backup directory>): set -e
# stops it at the first failed command. The backup is ONE directory marked
# COMPLETE, and every file below comes from it. Its marker, dump and recordings
# archive are checked before anything runs; the drive archives, in step 5.
set -eu
# A step the script cannot do for you stops it until you type yes.
ask() { printf '%s? Type yes: ' "$1"; read -r a; [ "$a" = yes ] || { echo "STOP: not confirmed: $1"; exit 1; }; }
B=$(cd "${1:?give the backup directory}" && pwd)
[ -f "$B/COMPLETE" ] || { echo "STOP: $B is not a complete backup"; exit 1; }
# The recording store is the one the backup recorded, never this shell's.
REC=$(cat "$B/recording-store")
case "$REC" in pg|fs) ;; *) echo "STOP: $B records no recording store"; exit 1 ;; esac
set -- "$B/$NS-"*.sql
[ "$#" = 1 ] && [ -f "$1" ] || { echo "STOP: $B does not hold exactly one dump"; exit 1; }
dump=$1
if [ "$REC" = fs ]; then
  set -- "$B/$NS-recordings-"*.tar.gz
  [ "$#" = 1 ] && [ -f "$1" ] || { echo "STOP: $B does not hold one recordings archive"; exit 1; }
  rec=${1##*/}
fi

# 0. Stop every wardynd replica; none starts again until step 3b. Then, while the
#    database you are replacing can still be read, record its revocation
#    high-water mark: every session it issued sits at or below it. The mark is
#    written to a file named for this installation before anything changes, and
#    stays there until step 3b has used it. A restore that stopped part-way
#    reuses it, or the database's current mark if that is higher (a restore given up
#    before step 3 left the database running on), never a lower value in its place.
#    It reuses a saved mark only after reading the database's own: if that read
#    fails, it stops, since nothing then shows the mark is still the highest.
#    Giving up before step 3 loads the dump? Remove the mark file it printed.
#    After step 3, apply the saved mark (step 3b) or rotate the session key (see
#    "Revocation order") before you remove it and start wardynd.
#    Run every attempt from this directory; only one runs per installation at a
#    time. (That database is gone, with no mark file? The script stops here:
#    see "Revocation order".)
id="project=${COMPOSE_PROJECT_NAME:-} ns=$NS"
M="$PWD/.wardyn-restore-mark-$(printf '%s' "$id" | cksum | cut -d' ' -f1)"
mkdir "$M.lock" || { echo "STOP: another restore of this installation holds $M.lock (remove it only if none runs)"; exit 1; }
trap 'rmdir "$M.lock"' EXIT
docker compose -f deploy/compose/docker-compose.yaml stop wardynd
#    Right after a host reboot postgres may still be starting, and a read made
#    too early would be taken for a lost mark. Wait up to 60 attempts a second
#    apart for it to answer; if it never does, the reads below stop as they do.
i=0
until docker compose -f deploy/compose/docker-compose.yaml exec -T postgres \
  pg_isready -h 127.0.0.1 -U wardyn -d wardyn >/dev/null 2>&1 || [ "$i" -ge 59 ]; do
  i=$((i + 1)); sleep 1
done
if [ -f "$M" ]; then
  { IFS= read -r stored && IFS= read -r hwm; } < "$M" || { echo "STOP: $M cannot be read: see \"Revocation order\""; exit 1; }
  [ "$stored" = "$id" ] || { echo "STOP: $M belongs to another installation"; exit 1; }
  case "$hwm" in ''|*[!0-9]*) echo "STOP: $M holds no mark"; exit 1 ;; esac
  if ! now=$(docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -Atc \
    "SELECT last_value FROM oidc_revocation_seq"); then now=; fi
  case "$now" in
    ''|*[!0-9]*) echo "STOP: $M holds a mark, but the database's cannot be read to check it: start postgres alone (step 2) and run again; if step 2 reset it and no dump has loaded since, see \"Revocation order\""; exit 1 ;;
  esac
  [ "$now" -le "$hwm" ] || hwm=$now
  { printf '%s\n%s\n' "$id" "$hwm" > "$M.new" && mv "$M.new" "$M"; } || { echo "STOP: mark $hwm not saved in $M: free space and run again"; exit 1; }
  echo "An unfinished restore of this installation left a mark: using $hwm"
else
  hwm=$(docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -Atc \
    "SELECT last_value FROM oidc_revocation_seq") || hwm=
  case "$hwm" in ''|*[!0-9]*) echo "STOP: no revocation mark read: see \"Revocation order\""; exit 1 ;; esac
  (set -C; printf '%s\n%s\n' "$id" "$hwm" > "$M") || { echo "STOP: mark $hwm not saved in $M: free space and run again"; exit 1; }
  echo "Saved mark $hwm in $M: giving up before step 3, remove it; after step 3, apply it (step 3b) or see \"Revocation order\" first"
fi
case "$hwm" in ''|*[!0-9]*) echo "STOP: $M holds no mark"; exit 1 ;; esac

# 1. Age key FIRST, before anything boots against the restored data — copy
#    it back into deploy/compose/.env (wherever you stashed it in backup
#    step 3 above).
ask "WARDYN_AGE_KEY is back in deploy/compose/.env"

# 2. Start Postgres ALONE, not the full stack, so nothing else touches the
#    database mid-restore. Restoring onto a HOST THAT ALREADY HAS DATA? Answer
#    reset: pg_dump's plain-SQL output re-creates the schema from scratch and
#    will collide with an existing one, so the script runs down -v itself, for
#    the installation step 0 named, after step 0 has saved its mark. Keep any
#    current spool/quarantine elsewhere first: down -v deletes the audit volume.
printf 'Does %s already hold a Wardyn database on this host? Type no, or reset to run down -v on it now: ' "$id"
read -r a || a=
case "$a" in
  no) ;;
  reset) ask "The spool and quarantine of $id are kept elsewhere"
    docker compose -f deploy/compose/docker-compose.yaml down -v || { echo "STOP: down -v did not finish"; exit 1; } ;;
  *) echo "STOP: not answered"; exit 1 ;;
esac
docker compose -f deploy/compose/docker-compose.yaml up -d postgres
#    A new database first runs a setup server that listens on no TCP port, so
#    wait for the real one, up to 60 attempts a second apart, before loading.
i=0
until docker compose -f deploy/compose/docker-compose.yaml exec -T postgres \
  pg_isready -h 127.0.0.1 -U wardyn -d wardyn >/dev/null 2>&1; do
  i=$((i + 1)); [ "$i" -lt 60 ] || { echo "STOP: postgres did not come up"; exit 1; }; sleep 1
done

# 3. Restore into it. -v ON_ERROR_STOP=1 makes the FIRST failed statement
#    abort the whole load with a nonzero exit, instead of silently skipping
#    it and leaving a partial database with no error.
docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -v ON_ERROR_STOP=1 wardyn < "$dump"

# 3b. A restore rewinds the sequence that orders revocations against sessions. Before any
#     wardynd starts, set it strictly above step 0's mark. A fixed increment cannot prove
#     that: restoring the same dump twice lands on the same value, below sessions issued
#     after the first restore. A dump from a release that predates the sequence has none:
#     run `wardynd -migrate-only` first, then this step.
docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -c \
  "SELECT setval('oidc_revocation_seq', GREATEST((SELECT last_value FROM oidc_revocation_seq), $hwm) + 1)"
rm "$M"

# 4. Recordings — `fs` store only; the default `pg` store already came back
#    in step 3.
if [ "$REC" = fs ]; then
  docker run --rm -v "$NS-recordings":/to -v "$B":/from alpine \
    tar xzf "/from/$rec" -C /to
fi

# 5. User drives — backup step 4's tarballs and .labels files. The dump in
#    step 3 brought back the drive ROWS; it holds none of the BYTES. Skip this
#    and the runner creates a fresh EMPTY volume on the drive's first use,
#    silently.
#    Re-create each volume under its original name, WITH THE LABELS RECORDED
#    BESIDE IT and with NO --opt (see "User drives on Docker": Wardyn refuses
#    to mount a volume that is not local-driver and option-free), then untar
#    into it. The recorded wardyn.subject is what lets the runner refuse the
#    volume to anyone but its owner: put it back exactly as recorded, and never
#    work out a value from whoever holds the drive and home now.
[ -f "$B/drives.list" ] || { echo "STOP: $B has no drives.list: see below"; exit 1; }
ids=$(docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -Atc \
  "SELECT id FROM user_drives" < /dev/null) || { echo "STOP: the restored database's drives could not be read"; exit 1; }
#    A label record is usable when it holds exactly one wardyn.drive line,
#    whose whole value is one drive id, exactly one wardyn.home line, which is
#    not empty, and the wardyn.managed=true line. usable prints that drive id.
usable() {
  [ "$(grep -c '^wardyn\.drive=' "$1" 2>/dev/null)" = 1 ] && [ "$(grep -c '^wardyn\.home=' "$1")" = 1 ] &&
    grep -q '^wardyn\.home=.' "$1" && grep -qxF 'wardyn.managed=true' "$1" &&
    sed -n 's/^wardyn\.drive=//p' "$1" | grep -xE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'
}
#    docker volume create also succeeds on a volume that already exists, and
#    a drive volume carries no installation label, so nothing on the volume
#    shows which installation or restore made it. Until this loop finishes,
#    only this restore may create, remove or replace a wardyn-drive-* or
#    wardyn-portal-* volume on this Docker daemon: no Wardyn server runs on it,
#    and no other restore or manual recovery runs either, even with every
#    server stopped. A Docker daemon of this restore's own meets that too. The
#    volumes are listed once, and any failure to list stops.
ask "Until this loop finishes, only this restore creates, removes or replaces drive volumes on this Docker daemon: no Wardyn server, other restore or manual recovery runs"
vols=$(docker volume ls -q) || { echo "STOP: the volumes on this host could not be listed"; exit 1; }
h=
while IFS= read -r v <&3; do
  f="$v.tar.gz"; l="$B/$v.labels"
  [ -f "$B/$f" ] || { echo "STOP: $f is missing"; exit 1; }
  id=$(usable "$l" 2>/dev/null) || id=
  [ ! -e "$B/$v.unresolved" ] && [ -n "$id" ] ||
    { echo "HOLD: $f has no usable label record: see below"; h=1; continue; }
  own=
  for i in $ids; do [ "$i" != "$id" ] || own=1; done
  [ -n "$own" ] || { echo "STOP: the restored database has no drive $id"; exit 1; }
  if printf '%s\n' "$vols" | grep -qxF -- "$v"; then
    echo "SKIP: $v already exists: see below"; h=1; continue
  fi
  set --
  while IFS= read -r x; do [ -n "$x" ] && set -- "$@" --label "$x"; done < "$l"
  docker volume create "$@" "$v" >/dev/null &&
  [ "$(docker volume inspect --format '{{.Driver}} {{len .Options}}' "$v")" = "local 0" ] &&
  docker volume inspect --format \
    '{{range $k, $val := .Labels}}{{$k}}={{$val}}{{println}}{{end}}' "$v" |
    cmp -s - "$l" &&
  docker run --rm -v "$v":/to -v "$B":/from alpine \
    sh -c '[ -z "$(ls -A /to)" ] && tar xzf "/from/$1" -C /to' sh "$f" ||
    { echo "STOP: $v is not restored: leave it in place and see below"; exit 1; }
done 3< "$B/drives.list"
[ -z "$h" ] || { echo "STOP before step 6: settle each SKIP and HOLD line, then run step 5's loop and 5b-6 by hand"; exit 1; }
#    A .labels record holds one key=value line per label its volume had:
#    wardyn.managed=true, wardyn.drive=<drive id>, wardyn.home=<home>, and
#    wardyn.subject=<hash> where it had one. The loop passes each line back to
#    docker volume create as a --label, for every wardyn-drive-* and
#    wardyn-portal-* volume.
#    Every file comes from the one directory step 3's dump came from: files
#    from two backup attempts must never both go into a volume. The loop restores
#    exactly the volumes drives.list names and stops on any missing
#    tarball; a backup with no list predates it and is restored by hand, as
#    for a missing label record below. The loop checks each
#    recorded drive against the restored database, not the API, because
#    wardynd is not running yet. It creates each volume new, checks that the
#    volume is local, option-free and carries exactly the recorded labels, and
#    checks that the volume is empty before writing any file. Any STOP, SKIP
#    or HOLD line stops the script before step 6.
#    SKIP: a volume of that name already exists. Creating it again would
#    not change its labels, and it may hold someone's files. If this loop
#    restored it on an earlier pass that did not stop on it, that is expected.
#    A volume a pass stopped on ("is not restored") may hold only part of its
#    archive, or may be one that was there before the pass: never remove it
#    on the strength of that line. Otherwise inspect it,
#    and back it up, before you decide whose it is. Remove it
#    (`docker volume rm`) only once you know, then run step 5's loop again by hand.
#    HOLD on a missing or unusable label record (an UNRESOLVED volume, or a
#    backup taken before step 4 recorded labels): nothing says whether the
#    volume had a wardyn.subject, or whose it was. Never create a managed volume for it by hand: one
#    without its wardyn.subject would mount for anyone who later resolves to
#    that drive and home. Untar it into a plain directory instead, and settle
#    with an admin and the person whose files it holds before the files go
#    anywhere. Then let that person's next run create the volume (the runner
#    stamps their wardyn.subject), and while no run uses it, untar into it.
#    That route is for a person's own home only. A t- (group) or p- (portal)
#    home is a shared folder with no wardyn.subject: keep its files in staging,
#    confirm the drive and the allocation it belongs to, let a run through that
#    allocation create the folder, and while no run uses it, untar into it.
#    host_path drives need nothing here — you restore that share yourself.

# 5b. Restore the matching audit-fallback directory and sidecars before
#     wardynd starts, preserving ownership/modes ("Audit fallback recovery").
ask "the matching audit-fallback directory and sidecars are restored"

# 6. Now bring up the rest of the stack.
make setup

# 7. Verify, by hand once the script ends — row count first:
#      docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -c "SELECT count(*) FROM audit_events;"
#    Startup already decrypts the persisted signing key and fails closed if
#    the age key does not match. Also verify an application secret, which a
#    row count cannot prove: launch a run against any workspace/policy that
#    depends on a previously-stored secret and confirm it starts without a
#    decrypt error (see docs/operations/secrets-and-keys.md "Rotating the age key"):
#      wardyn run --agent claude-code --workspace <workspace-id>
#    and, if this deployment allocates user drives, that a drive came back with
#    its bytes rather than as a fresh empty volume — step 5 is the only thing
#    that puts them there:
#      docker volume ls --filter label=wardyn.drive=<drive id>
#    then launch one run WITH a drive (the console's new-run form, or POST /runs
#    with a `drive` selection — there is no CLI flag for it) and confirm
#    /home/agent/drive holds that person's data rather than an empty directory.
```

> [!WARNING]
> `make reset` runs `compose down -v` after a confirmation prompt
> ([`scripts/up.sh`](../scripts/up.sh) `cmd_reset`): Postgres, recordings and the audit sink all go,
> with no backup counterpart. It leaves `.env` — and so the age key — alone.
> `make compose-down` stops the stack and keeps the volumes.

### Recovery set by deployment

A recovery set is five items, and each deployment keeps them in different places.
Take them together, with the writer stopped ("Back them up" step 0 for Compose;
the equivalents below). This table says what to collect and where it lives; the
commands are the ones in "Back them up" and "Restore them", and in
[Kubernetes: day-2](#kubernetes-day-2) for the chart.

| Deployment | Database | Age identity and keys | Recordings (file store only) | Drives | Audit spool, `.consumed`, `.quarantine` |
|---|---|---|---|---|---|
| **Compose** | The `postgres_data` volume; the dump comes from the `${WARDYN_NS:-wardyn}-postgres` container. | `WARDYN_AGE_KEY` in `deploy/compose/.env`, plus the file `WARDYN_PLATFORM_KEY_FILE` names if you set it. With `WARDYN_KEK=transit`, `azurekv` or `awskms`, the key lives in the external key service (Vault, Azure Key Vault or AWS KMS), which you back up separately. | The `${WARDYN_NS:-wardyn}-recordings` volume, only under `WARDYN_RECORDING_STORE=fs`. The default `pg` store is already in the dump. | One Docker volume per drive per resolved home (each person's own home, and a team drive's one shared home), named `wardyn-drive-<drive-id-hex>-<home>` (`wardyn-drive-<drive-slug>-<home>` on a drive on the older `slug` naming scheme) and labelled `wardyn.managed=true`. A team drive also has one volume per portal allocated to it, named `wardyn-portal-<drive id>-<home>`. A `host_path` drive is `<host_root>/<home>` on a share you already back up. | The `audit` volume, `<project>_audit`, mounted at `/data/audit`: `audit-spool.jsonl`, `.consumed` and `.quarantine` (`WARDYN_AUDIT_SPOOL` on the `wardynd` service in [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml)). |
| **Managed desktop** | The `postgres_data` volume of the Compose project `wardyn-desktop` (the `compose` helper in [`deploy/desktop/wardyn-desktop.sh`](../deploy/desktop/wardyn-desktop.sh)). Stop the converge job first (`wardyn.timer` on Linux, the launchd job on macOS), or it restarts the stack under you. | **Not in the set, deliberately.** `age.key` stays on the device ([DESKTOP.md](DESKTOP.md#why-agekey-never-rides-in-an-mdm-payload)). Restored on the same device, with its `age.key` in place, the stored secrets open again and the console comes back. Restored onto a replacement device, which mints its own `age.key`, wardynd cannot open the boot keys in the restored database and stops before it serves, so there is no console; the recordings, the drive volumes and the database's rows other than its sealed values stay readable offline. If you set `WARDYN_PLATFORM_KEY_FILE`, keep that file. | The `${WARDYN_NS:-wardyn}-recordings` volume, only under `WARDYN_RECORDING_STORE=fs`. | One Docker volume per drive per resolved home, as on Compose. | `/data/audit/audit-spool.jsonl`, `.consumed` and `.quarantine`, on the project's `audit` volume. |
| **Helm** | The Postgres you operate (`postgres.dsn`); the chart renders none. Use that Postgres's own backup. | The Secret holding the `age-key` entry (`secrets.ageKeyFromSecret=true`), `secrets.ageKey`, or an operator-owned Secret named by `secrets.ageKeySecretRef`, or the key wired through `env`/`extraEnv`; the `WARDYN_PLATFORM_KEY_FILE` file if set; or the external key service for Vault Transit, Azure Key Vault or AWS KMS. `secrets.allowEphemeralAgeKey=true` makes a backup unrecoverable. | The PVC, with `persistence.enabled=true` (store `fs`). With `persistence.enabled=false` the store is `off`; `env.WARDYN_RECORDING_STORE=pg` puts them in the dump. | One PVC per drive per resolved home (each person's own home, and a team drive's one shared home), named `wardyn-drive-<drive-id-hex>-<home>` (`wardyn-drive-<drive-slug>-<home>` on a drive on the older `slug` naming scheme), and one claim per portal a `k8s_pvc_static` team drive is allocated to, named `wardyn-portal-<drive id>-<home>`: a snapshot per claim ("User drives on Kubernetes"). | `<persistence.mountPath>/audit-spool.jsonl`, `.consumed` and `.quarantine` on the PVC. With the default `persistence.enabled=false` they sit on a `/tmp` emptyDir, so the precondition is: enable persistence, or drain and copy them before scaling to zero. |

**Inventory.** `wardynd -recovery-inventory`, run with the daemon's environment, prints each item above as JSON with its location for the deployment it sees. It sees Helm only in the chart's pod, which carries `WARDYN_POD_MANAGED_BY=Helm` from the chart's own `app.kubernetes.io/managed-by` label; running in some other pod is not enough, and the sandbox runner never decides it (the chart's `k8s.enabled` is off by default). Anywhere else the deployment is `unknown`: a Compose or managed desktop container carries no signal, and `WARDYN_MANAGED_DIR` is only a mount, which a plain Compose install may use too. Each location then names the Helm, the Compose and the managed desktop place, and `deployment_note` says how to tell them apart. The drives item describes the objects to copy, one per drive per resolved home with a team drive's shared home once, plus one per portal a team drive is allocated to, and never counts them. It opens no database connection and reads no key; only setting names appear, never values ([design](design/0.9/recovery-set.md#12-slices)).

**Disk drives on Macs.** A `mac_disk` drive's image sits on one Mac runner, outside every volume above. The inventory lists it as `mac_disk_images`, naming the Mac and the image. Quiesce its writers and copy it sparse: `cp -c` on the same APFS volume, otherwise `rsync --sparse` ([steps](operations/recovery-rehearsal.md#take-a-set)). A rehearsal keeps the image under the scratch set and never touches the Mac. Restore it only in a real recovery, on the Mac `home_runner_id` names with its writers quiesced, never over a working image.

**Manifest and rehearsal.** `-recovery-manifest` ties the dump to the spool, recordings and drive bytes, `-recovery-verify` refuses a mismatched pair, and `-recovery-rehearse` proves the set on a scratch database: [Recovery set and restore rehearsal](operations/recovery-rehearsal.md).

**Rules for every row.**

- **Custody.** Keep the keys apart from the data, in a secret manager, never in
  the same archive as the dump. Everything else here is sensitive in plaintext
  too (a dump holds the audit trail and sealed secrets; recordings and drives
  hold whatever the agent saw), so write mode-restricted tarballs.
- **Order.** Stop the writer, preserve ownership and modes, restore the key
  first, load with `ON_ERROR_STOP=1`. The cursor identifies spool bytes, not a
  database snapshot: never pair a newer cursor with an older dump.
- **Older dump.** Restoring an older dump rolls back `audit_events`. Export the
  live trail first.
- **Revocation order.** With no high-water mark (the replaced database is lost),
  no value proves the sequence is past every session it issued, so do not pick one.
  End every console session instead, with every wardynd still stopped: after step 3
  has loaded the dump and before step 3b, replace the session key the way
  [the boot keys are replaced](operations/secrets-and-keys.md), so the next boot
  mints a new one:
  `docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -c "DELETE FROM secrets WHERE owned_by = '' AND name = 'wardyn-session-key';"`,
  with the installation named as in the block above.
  Then run step 3b with `0` in place of the mark. Every person then signs in again.
- **Drives.** Record the volume to drive id to person map at backup time. After
  a restore, a volume you recreate by hand is adopted by name, so the
  `wardyn.drive=<id>` label is the only check that it belongs to the right drive.
  A volume recreated without that label is adopted unchecked, so set the label when you
  recreate it (`driveVolumeAdoptable`, [`internal/runner/docker/driver_volumes.go`](../internal/runner/docker/driver_volumes.go)).
- **Hybrid desktop.** A device re-enrols with a fresh enrolment token. Never
  restore a revoked device.

> [!IMPORTANT]
> **What is not proven.**

- The commands in the day-2 section were exercised once against a throwaway kind cluster.
- Only `wardynd -recovery-rehearse` rehearses a restore, and only for the set you run it on, so none of the above is validated end to end until you do ([Recovery set and restore rehearsal](operations/recovery-rehearsal.md)).
- Loading a dump into a scratch database proves the SQL loads, and nothing more: a row count does not show that the
  key works, and it does not show that the drive bytes are intact.

## The audit log: integrity, retention, erasure and leavers

### The audit log can't quietly rot

- "Append-only" here is enforced by the database, not by convention.
- A row-level Postgres trigger rejects `UPDATE` and `DELETE` on `audit_events`, and a
  statement-level guard (migration `0004`) rejects `TRUNCATE`.
- All three are asserted in `TestPG_AuditAppendOnly_TriggerRejects`
  ([`internal/store/store_pg_test.go`](../internal/store/store_pg_test.go)), so an operator with direct database access
  cannot rewrite or silently thin the trail through Wardyn's own schema.

- **Those triggers are re-checked on every boot**, because `schema_migrations` records a *filename*.
  - Once a migration has run, an owner who later `DROP`s or `DISABLE`s one of its triggers leaves a database every
    later start reports as fully migrated.
  - `Migrate` now reads `pg_trigger` after the migration loop (`ensureAuditTriggers`,
    [`internal/db/db.go`](../internal/db/db.go)).
  - A missing or disabled **hash-chain** trigger is RESTORED.
  - Its migrations are idempotent and replayable, and the boot log says so at ERROR, because rows written while it was
    gone are unchained and the verify sweep will name them.
  - A missing or disabled **append-only** trigger makes `wardynd` REFUSE TO START: restoring it means replaying the
    initial schema, which is a far bigger blast radius than stopping and telling you.
  - Either way the process no longer continues silently on a table whose guards are gone.

- The same read also asks what ELSE is armed on that table, because the shipped guards being present is not the same
  as nothing standing beside them.
  - A **row-level `BEFORE INSERT` trigger Wardyn does not ship** makes `wardynd` REFUSE TO START, whatever it is
    called.
  - Such a trigger is handed `NEW` and whatever it returns is what Postgres stores, so it can rewrite any field,
    choose `prev_hash`/`row_hash`, or `RETURN NULL` to make the event vanish.
  - And the row it leaves behind is internally consistent, so the verify sweep below reports the log **clean**.
  - Any other unexpected trigger (`AFTER`, statement-level, or bound to another event) cannot alter the stored row, so
    it is named in the boot log at ERROR rather than refused.
  - A deployment may legitimately hang a replication or notify trigger off this table.
  - Such a trigger's function runs inside the audit function that fired it, with that function's `search_path` unless it sets its own.
  - Since migration `0285` that path is `pg_catalog, pg_temp`, so the function must name every table, sequence and function it uses with its schema, or set its own path ending in `pg_temp`.
  - A name it leaves bare is not found and the audit write fails, or a bare table name resolves to a temporary table of the writing session.
  - Each start names, in a warning, any such trigger whose function sets no search_path, and the boot canary's refusal names them too.

- The boot does more than count triggers.
  - After the catalog check, wardynd appends ONE synthetic audit row inside a transaction it always rolls back and
    asserts it came out chained — `row_hash` set, and `prev_hash` equal to the head read under the same lock.
  - A chain that demonstrably does not chain REFUSES THE START:
    - the trigger can be present, enabled and correctly named and still not work (that is the `0057` state `0058`
      repaired),
    - and a wardynd serving over it writes a log the verify sweep reports as broken for as long as it runs.
  - A canary that could not be RUN — the chain lock was busy, or the statement was cancelled — is reported at ERROR
    and the boot continues, because those are bounded and self-clearing.
  - In the split-role posture the canary runs on BOTH pools: the migrator's, at the end of `Migrate`, and the app
    role's, which is the connection every audit row is actually written on.

- A trigger you have hardened with `ALTER TABLE … ENABLE ALWAYS TRIGGER` (`tgenabled='A'`, so it fires even under
  `session_replication_role = replica` — the bypass the sweep otherwise only catches after the fact) is left
  **exactly as it is**.
  - And that holds across an upgrade, not just across a restart.
  - The boot check counts `'A'` as firing, never re-creates it as plain `'O'`, and never refuses over it.
  - `Migrate` reads which triggers are hardened *before* it applies anything and re-applies `ENABLE ALWAYS` to any the
    run reverted.
  - That re-apply runs on **every** exit from the migration run, not only a clean one —
    - a migration that fails loudly by design (0059's colliding `home_override`, 0060's out-of-set
      `api_tokens.role`) and a boot whose own deadline expires mid-run both reach it,
    - the latter on a context the boot cannot cancel, because by then the trigger-defining files have already
      committed their `CREATE TRIGGER` and the hardening would otherwise be unrecoverable, and on a new connection
      when the deadline closed the migration's own in the middle of a file:
    - the next boot reads the reverted `'O'` as the shipped state and finds those files already recorded applied.
  - Every migration that redefines an audit trigger ends in `CREATE TRIGGER`, which always yields `'O'`, so without
    that the 0.7 upgrade would have quietly stripped the hardening off a 0.6.x deployment that had installed it.
  - The restore is narrow.
  - A trigger you never hardened is never promoted to `'A'` on your behalf — and if it cannot be re-applied the boot
    log says so at ERROR and names the statement to run.
  - `'D'` (disabled) and `'R'` (replica-only, which does not fire for ordinary writes) are correctly read as not in
    force.

- A failed Postgres write falls back to a local spool, under conditions.
  - When a Postgres write fails and the spool is available, the event is fsync'd, one JSON line at a time, to a local
    append-only spool (`WARDYN_AUDIT_SPOOL`, default `./data/audit-spool.jsonl` —
    [`internal/api/auditspool.go`](../internal/api/auditspool.go)), and a background drain replays it into Postgres once
    the store recovers.
  - It catches the event only if the spool is available and its own write succeeds. It does not guarantee that no event
    is lost.
  - An empty environment value is ignored, so `WARDYN_AUDIT_SPOOL=` keeps the default path. Only the flag `-audit-spool=`
    (empty) disables the spool. With no spool a failed write is logged only (`AUDIT WRITE FAILED`).
  - A spool that cannot be opened at boot is also absent: one WARN, `audit spool unavailable (failed audit writes will
    be logged only)`, and wardynd carries on. With `WARDYN_AUDIT_STRICT` on, wardynd refuses to start instead and names
    the path; `-audit-spool=` (empty) is how to run strict audit without a spool.
  - When the append itself fails (a full disk, a failed write or fsync), wardynd logs
    `AUDIT FALLBACK SPOOL FAILED (EVENT LOST)` at ERROR with the action. That event is not durably kept (a failed
    fsync can still leave its line on disk): alert on that line.
  - A populated or drained spool, or an offline receipt, does not prove that no event was lost. Reconcile an outage
    window with `GET /audit/chain/verify` and the `wardyn_audit_spool_lines` gauge.
  - Strict audit (`WARDYN_AUDIT_STRICT`) is separate: it refuses a covered change (`503 audit_unavailable`) when its
    intent row cannot first be written to the store. It does not make event capture complete.
  - The spool is per-process by design: the fallback for one pod's failed write, each `wardynd` draining its own back
    on recovery (see [High availability](#high-availability)).
    - A maintenance command run beside `wardynd` appends to the same file under a file lock, so the drain keeps its rows. A filesystem with no file locks does not give that.
    - If someone deletes the spool file while `wardynd` runs, `wardynd` makes it again at the next append or drain pass, with the events that still waited in it, and logs `the audit spool file was deleted` at ERROR. A restart before that, or another file already at that path, loses them; the second logs their `waiting_bytes` at ERROR.
    - A process that stops while it holds that lock makes each append beside it try the lock for 5 seconds. The append then fails, and its caller logs `AUDIT FALLBACK SPOOL FAILED (EVENT LOST)`. Before that, an append waits for a drain pass of its own process, up to 15 seconds. Disk reads and writes add to both. A drain pass drops nothing and tries again at the next tick.
  - A spooled decision the egress proxy posted is answered 202, and the clocks move then: its activity moves the
    run's idle and agent-activity clocks to the row's time, never back. Its counts (denial, re-auth timeout), the
    upstream fault hint and its audit sink copy move at its row's first database append: the proxy's direct retry or
    one replica's drain. The hint follows the latest fault or recovery by row time, so a late fault leaves a cleared
    hint alone. A drain more than 24 hours after the first append stores and applies the row again.

> [!IMPORTANT]
> **What the drain does not restore: the off-box hash series.**

- The chain hashes are filled by the Postgres write itself (`RETURNING`, `store.InsertAuditEvent`), so an event whose
  write failed fans out to the sinks with **no** `prev_hash` or `row_hash` on it at all —
  - both fields are `omitempty`, so they are simply absent —
  - and the drain replays it through the RAW store recorder, deliberately not through the sink fanout (a replay into
    a still-down store has to be retryable, not re-spooled),
  - so it is never streamed a second time.
- Two exceptions never reach the sinks while spooled: a row that waited under the pending key, and a decision post's row.
  - The drain streams each once, after the store first takes it, with its hashes.
  - It arrives late and out of `seq` order, so a consumer that checks chain continuity in arrival order sees a gap, then the fill.
- The queryable trail heals completely; the SIEM's head-hash series does not.
- Across an outage window a SIEM holds those events unchained, and the rows they become are chained when the drain
  replays them, interleaved with whatever else is being written then.
- So reconcile that window with `GET /audit/chain/verify` and the `wardyn_audit_spool_lines` gauge, not with the sink
  stream.

- **One line the store will never accept does not wedge the rest.**
  - A rejection that cannot resolve — a `CHECK` violation, a payload a column type refuses, a hand-edited line, an
    event shape from another binary version.
  - It used to sit at the head of the spool and stop every event behind it from ever replaying, with no signal but a
    `wardyn_audit_spool_lines` gauge that stopped falling.
  - After three consecutive rejections of the same line the drain now tries the lines *behind* it,
    - and **only if the store accepts one** (proving it is up, and that the problem is that line) moves the rejected
      line to `<spool>.quarantine` —
    - fsync'd there before it leaves the spool, verbatim, so each line is a valid JSONL record: once the cause is
      fixed, wardynd re-feeds them itself at the next start, and a line it cannot (see below) is recovered by the
      stopped, append-only steps below, never by moving the whole file over the spool.
    - At each start wardynd tries each quarantined line once more: a line the store now takes is recorded and
      leaves the quarantine file, and the gauge falls with it; a line still refused stays, byte for byte. The pass
      runs once per start. If the store is unavailable, or a timeout, a deferred seal or a lock wait stops it, the
      rest wait for the next start and a warning says so (counts, reason and the class of the store's last refusal,
      never its text), because the drain's ticker reads only the main spool. A recovered decision row is stored once
      only if it arrives within 24 hours of its first append.
    - A record up to 64 MiB is read and tried one at a time, however long. A longer one is copied back unread and the
      warning counts it. To recover it, stop wardynd and keep the original file. Append exactly one complete,
      newline-terminated record to the spool, adding a newline first if the spool's last byte is not one, or the
      record joins a torn tail and the drain discards both. Sync the file, then start wardynd; a pure append keeps the
      cursor. First confirm the underlying refusal is fixed: a still-refused head over 64 MiB fills the drain's whole
      read window and delays the rows behind it. Confirm the event id in the queryable trail before deleting its line
      from `<spool>.quarantine`, again with wardynd stopped. With Helm HA both files live in the pod's own emptyDir:
      copy the owning replica's recovery files off before deleting or replacing that pod.
  - A store that is simply down accepts nothing, so nothing is ever quarantined during an outage.
  - Before the move, the drain writes an `audit.spool.quarantine` row on the event's run, if any, so a confined
    workspace replay of that run ends as failed, not clean; if the store refuses that row too, the line stays.
    The row stays when a later start re-feeds the event (the trail is append-only) and the failed verdict is not
    rewritten: find the recovered event on that run's audit pages by comparing event ids with the row's target (a
    filter on target finds the note, not necessarily the event), and replay again for a fresh verdict.
    A row that carries an MCP server's key (`mcp_sandbox`, for an event that server's proxy wrote) does not fail
    the agent's replay, and one written again without data still does.
  - Each move logs at ERROR with the event's id and action and raises the `wardyn_audit_spool_quarantined_total` gauge:
    alert on a non-zero value, because a spool that has drained back to 0 no longer implies the queryable trail is complete.
  - The gauge is **re-read from the sidecar at startup** (and falls when a start re-feeds lines), so it survives a
    restart the way the condition it reports does.
  - A restart in place does not clear the alert while the events are still sitting in `<spool>.quarantine`.

> [!WARNING]
> **That is as durable as the spool's directory, and no more.**

- It holds where the spool has durable storage: compose's `audit` named volume, or a chart install with
  `persistence.enabled=true`.
- It does **not** hold on the chart's shipped default, where `WARDYN_AUDIT_SPOOL` renders to `/tmp/audit-spool.jsonl`
  and the only `/tmp` volume is an `emptyDir`
  ([`deploy/helm/wardyn/templates/deployment.yaml`](../deploy/helm/wardyn/templates/deployment.yaml), which says so
  itself: "durable across a container restart, not a reschedule").
- A redeploy — `helm upgrade` recreates the pod, the chart's `Recreate` strategy — or a pod reschedule
  gives the new Pod a new empty directory.
- So the counter reads 0 again and the permanently-refused events it accounted for are gone with it.
- wardynd says so at every boot rather than leaving it to be inferred from a counter that silently reset.
- It WARNs `the audit
  spool is on ephemeral storage; a redeploy or reschedule discards un-drained
  events AND the quarantine sidecar`, and the remedy is the one that line names —
  point `WARDYN_AUDIT_SPOOL` at durable storage (`persistence.enabled=true` on the
  chart, the `audit` named volume on compose).

- **Two limits of that rule, stated.**
  - First, the probe needs a line BEHIND the suspect to land, so two or more *adjacent* unacceptable lines still
    wedge —
    - the second rejection in a pass is read as "the store is down",
    - which is the right reading for every other cause of two rejections in a row and the price of never
      quarantining during an outage.
  - A run like that is exactly what "an event shape from another binary version" produces.
  - It is not silent: the held-back line is logged at WARN by event id every tick, which reads differently from the
    drain-deferred line an outage produces, and the spool gauge stays flat.
  - With the store demonstrably up and that WARN repeating, triage the spool by hand. Do not hand-move a run's
    events into `<spool>.quarantine`: that skips the `audit.spool.quarantine` row wardynd writes first, so a confined
    replay of the run can look clean despite the missing event. Leave a permanently refused run-scoped row in the
    main spool until the underlying cause is corrected. For a run already
    triaged by hand, treat its earlier verdict as unverified: recover the event, then replay again for a fresh one;
    a byte backup is no substitute for the row. For events of no run, stop wardynd, move the head lines yourself,
    delete `<spool>.consumed` (the cursor names byte offsets, which the edit moved; replay then restarts from the
    beginning, at least once) and start it again. Never edit either file while wardynd runs: its lock cannot cover
    your edit.
  - Second, one drain pass is deadline-bounded: its store calls and its waits for the file lock end after 15s, half the
    tick. The disk copies and syncs that retire what landed have no limit.
  - A lock inside `wardynd` is held across the store call, so a call that never returns would otherwise stall every
    request whose own audit write falls back to the spool. The file lock is not held then, so a maintenance command can append.
  - It is reachable without any Wardyn bug since the chain trigger began taking the serializing lock: an external
    session that inserted into `audit_events` and left its transaction open holds it.
  - A pass that times out keeps what landed before that, counts nothing against any line (a store that never answered
    has rejected nothing), and retries the rest on the next tick.

- **The synchronous side is bounded too, at 5 seconds** (`db.AuditChainLockTimeout`).
  - Since `0056` the chain trigger takes that lock on *every* insert into `audit_events`, so one transaction that
    inserted an audit row and stayed open holds up every audit write in the process.
  - And nothing in Wardyn has to misbehave for that: a psql session, a seed script, a paused migration tool will do.
  - A request-path audit write that cannot get the lock within 5s **fails, and the event goes to the local spool** to
    be replayed when the lock clears.
  - That is the same degraded path a store outage uses, not a dropped event.
  - At most four of a replica's own audit writes (those not made inside a larger transaction) wait for the lock at once (half the database pool when that is smaller).
  - A write that finds every turn taken waits inside the same 5 seconds and then goes to the spool the same way.
  - Writes made inside a larger transaction, such as a runner's decision upload or a credential mint, are not counted and wait as before.
  - The one exception is a **credential mint**, whose audit row shares the mint's transaction: there the timeout
    refuses the mint, because a credential that could not be audited is not one to issue.
  - The bound is `lock_timeout`, set `LOCAL` on the audit transaction, so it fires only while WAITING for the lock.
  - A slow-but-progressing insert is never aborted by it — and it is deliberately shorter than the drain's 15s pass,
    so the request path yields before the background drain does.
  - The wait for a turn is not `lock_timeout`: a write queued behind four slow but progressing writes can go to the spool after 5 seconds with no lock stuck.

- **Strict audit (`WARDYN_AUDIT_STRICT=on`, flag `-audit-strict`, default off).**
  - With strict mode on, a covered change is refused if its audit intent row cannot be written first.
  - Before the change's handler runs, an `audit.intent.record` row is written straight to the store, with no spool
    fallback.
  - The row names the method, the resolved path, the route, the path's ids, the caller (`actor`), the request id and the
    body's SHA-256, never the body.
  - The path, each id and the request id come from the caller, so each is cut to 512 bytes, as an audit target is.
  - If that write fails, the request is refused `503 audit_unavailable` and its handler never runs.
  - The handler's own detailed row can still spool: it is written after the change, as with strict mode off.
  - Covered: every POST, PUT, PATCH and DELETE under `/policies`, `/governance`, `/approvals`, `/permissions` (grants, enforcement and availability),
    `/drives/grants`, `/wall-presets`, `/templates`, `/me/walls`, `/agent-rules`, a runner's walls (`/me/runners/{id}/walls`
    and `/runners/{id}/walls`), `/assistant/settings`, `/assistant/sessions` and `/assistant/preview`.
  - Not covered, because each reads and answers and changes nothing: the POSTs `/policies/grade`, `/governance/check`,
    `/governance/dry-run`, `/governance/approval-rules/dry-run`, `/templates/import`, `/templates/{id}/policy-check` and
    `/assistant/preview`.
  - The row is written for every covered request that passed sign-in, one its route then refuses included, so it says a
    change was asked for, not that it happened.
  - The trade: while the store cannot take writes, covered changes are refused instead of being queued.
  - Under `WARDYN_AUDIT_SEAL`, a row whose subject key cannot be had is refused too, since such a row waits only in the
    spool.
  - Configured sinks get an intent row only after the store has taken it; a store write that failed sends them nothing.
  - A sink that fails does not undo an intent row the store took, and the change goes ahead.
  - That is the intent row only: the handler's own row reaches the sinks as every row does, even when the store
    write failed and the row spooled.

> [!IMPORTANT]
> **Set the two server-side timeouts** on the database Wardyn uses.

- Wardyn bounds its own waits, but the *holder* is the actual problem, and only Postgres can end it.
- `idle_in_transaction_session_timeout` (a few minutes) reaps the stray open transaction that causes this, and
  `statement_timeout` bounds anything else that runs away.
- Neither is set by default (`SHOW idle_in_transaction_session_timeout` returns `0` on a stock server), and Wardyn does
  not set them for you.
- They are cluster policy, and a value that suits your maintenance jobs is not one Wardyn can guess.

- **Scraping `/metrics` is not one of the things that lock stalls**.
  - The spool gauges are served from counters, not from a read of the spool file, so a scrape answers in constant time
    while a pass is stuck on a blocked store.
  - Rows a maintenance command appended are in `wardyn_audit_spool_lines` from this replica's next append or drain pass, normally within 30 seconds. While the spool file cannot be read, the count can be wrong, but it is not 0 while events wait, and `wardynd` logs `audit spool lines could not be counted`. `wardyn_audit_spool_bytes` is 0 while the file's size cannot be read.
  - It has to — those gauges are how you see the outage, and a scrape that waited on the drain lost the whole
    response, `wardyn_store_up` included, once per tick for as long as the condition lasted.

- **Recovering a backlog costs what the backlog costs.**
  - A pass replays a bounded batch and retires it by advancing a read offset;
    - the file is physically compacted only once the replayed prefix is at least as large as what is left,
    - so each compaction halves it and a full drain writes at most about twice the backlog rather than once per batch.
  - The consequence to know is that mid-drain the spool FILE can still hold lines that have already reached the store —
    - `wc -l` on it is not the backlog, `wardyn_audit_spool_lines` is —
    - and that an unclean stop mid-recovery can replay the not-yet-reclaimed prefix.
  - A replayed line whose event the store already holds (same `id` and `time`) adds no row, so the trail keeps one;
    the audit sinks may still receive it again.
  - The spool replays at least once for this reason (a crash between the store write and the trim).
  - This widens that window in exchange for not fsyncing the whole backlog once per batch onto the volume the database
    is recovering on.

- A runner's event the organisation can never accept is acknowledged only after its `runner.event.refuse` row commits,
  so the runner stops resending it and nothing it sent is dropped without a row; a refused action result also closes
  its action as `refused`; at most 32 such rows an hour are written per runner, whichever replicas take its events
  and across a restart, before one `suppressed` row stands for the rest.

### Rotating a service grant's client secret

1. Ask the identity provider for a second secret on the same client.
2. Send `PUT /api/v1/model-providers/{id}/service-grant/secret` with the destination fields, the new `value` and `"stage": true`. Add `client_secret_valid_until` (RFC 3339) if the secret has an end date.
3. Send `POST /api/v1/model-providers/{id}/service-grant/secret/promote`. The next token request uses the new secret.
4. Retire the old secret at the identity provider.

- Until the promotion, token requests use the current secret only, and a refused request never falls back to the staged one.
- `DELETE /api/v1/model-providers/{id}/service-grant/secret/staged` drops a staged secret. A plain write also drops it.
- `GET /model-providers` shows each grant's end date, `client_secret_expiry` and staged secret. Operator setup warns 14 days before the date and fails once it has passed. Tokens are still requested.
- A server older than 0.11.2 answers `400` to `stage` or `client_secret_valid_until` and does not know the promote and discard routes. Retry once every server is upgraded.
- An older server's plain write leaves the replaced secret's dates and staged listing behind. Write the secret again from an upgraded server.

### Authenticating a service grant with a key (private_key_jwt)

A service grant can prove its identity to the identity provider with a signed client assertion instead of a client secret. Wardyn makes an RSA key for each grant and never shows the private half.

1. Set `client_auth` to `private_key_jwt` and `client_assertion_audience` on the grant.
2. Send `POST /api/v1/model-providers/{id}/service-grant/key` with `alg` (`PS256` for Microsoft Entra ID, whose documentation asks for it; `RS256` where the authority supports only that) and the destination fields.
3. Register the answer's `certificate_pem` with the authority (Entra ID: Certificates & secrets > Upload certificate), or its `jwks`.
4. Retire the old client secret.

- **The audience** is the authority's issuer identifier (RFC 10070). Microsoft Entra ID's documentation uses the token endpoint URL.
- **`client_assertion_typ`**: leave it unset to send `typ: JWT`. Set `client-authentication+jwt` where the authority wants RFC 10070's explicit type.
- **The assertion**: `iss` and `sub` are the client id. It lives 120 seconds, and its `jti` is new on every request. Keep wardynd's clock in sync.
- Register a grant's certificate with one authority only.
- **Rotation**: stage a key (`POST .../service-grant/key` with `"stage": true`), register its certificate, promote it with `POST .../service-grant/secret/promote`, then remove the old certificate at the authority. `DELETE .../service-grant/secret/staged` discards a staged key.
- The certificate's end date drives `expiry` and the setup warning. Wardyn keeps signing after it, and the authority may refuse.
- **Switching from a secret**: token requests fail until the key is generated and registered, and running runs on the provider are refused their next token, as with any grant change. For no gap, add a second provider with the key grant and move agents to it.
- **Upgrade and rollback**:
  - While an older server is connected, the `private_key_jwt` method and the key route answer `503`.
  - Before running an older server, switch every key grant back to a client secret, or remove it.
  - An older server sends nothing for a key grant, and drops `client_assertion_audience` and `client_assertion_typ` when it saves settings.

### A service grant's token request: timing, recording and limits

A model provider's service grant asks its identity provider for a token. These are the bounds an operator can rely on, and what each one leaves out. The bounds come from the design and the code; they are not measured times.

- **Timing.**
  - Each attempt, its one retry included, is limited to 25 seconds, and runs apart from the caller, which leaves at its own deadline. One try's reads, the secret's lock and the token request are limited to 10 seconds; the publication, the re-reads after a failure and the status write get 5 seconds each.
  - The background refresher passes once a minute, 8 attempts at a time. A rotation or a removal reaches a server within about 90 seconds: up to 60 seconds to the next pass, 5 seconds of reads and one 25-second attempt. Each further 8 due rows that are slow at the same time add 25 seconds, and so does a pass that runs past 60 seconds.
  - A failed request shows when its attempt returns, at most 25 seconds after it began.
- **Recording.**
  - A successful token request means the provider issued a token. A `model_provider.service_grant.mint` success row without `superseded` records a committed publication; a newer cached entry can still win the cache, and nothing says anything received the token.
  - A publication that does not commit is settled afterwards, or written to the audit spool when the database is down. The database therefore holds every mint row except one whose publication and settle both failed, or one that could not be prepared, in which case the token is not published.
  - A row that failed both ways is logged under `AUDIT WRITE FAILED:` with its `event_id`, a `disposition`, `commit_unknown` and `spool_append_failed`. The disposition is `lost` only when no spool is set and both failures were definite. It is `unconfirmed` when a commit's answer was lost, or the spool's append failed, because that line may still be on disk. A failed append logs `AUDIT FALLBACK SPOOL FAILED (EVENT LOST)`, the line the spool alert matches, even when a commit's answer was lost too.
- **Sink copies.**
  - Each server sends a copy of a mint row to the audit sinks after the row is recorded, from a queue of 64, in queue order and not commit order. Delivery is best effort.
  - A full queue or a stop drops copies. The server logs the ids of what it dropped and counts each once. The one copy being sent at a stop may still reach the sink, and the log says it is unconfirmed.
  - When a commit's answer was lost and the database then settles the row, the copy is of the canonical row. Only the spool fallback after an unknown commit sends no copy: the database row is the record.
- **Requests in flight.**
  - A server has 16 permits, one for each token request in flight and each mint row not yet recorded. Several can be for one grant. An attempt that finds none sends nothing.
  - One refused before its record read reads nothing, and answers from a token already published with more than a minute left, or `unavailable`. One refused at the final reservation may have read the record, and answers `unavailable`.
- **Writers wait.** A write to the secret or to the site settings waits behind each publication that overlaps it. That is normally under 5 seconds, and longer when the publication's client has given up and the database has not yet ended its transaction.
- **What none of this covers.**
  - A write that changes the stored value without a new revision: a direct write to Vault or Key Vault, or an external write whose row update failed and whose route answered an error. A request that races it may send either value, each only to its own destination. Write the secret again; that write commits a new revision.
  - A token issued before a removal or a rotation. It stays usable by a proxy lease or a consumer until the lease ends or it expires, and Wardyn does not recall it.
  - A cached token published before a rotation can still be returned to a request whose read began before the rotation committed.

### The hash chain — what a rewritten row looks like

- The triggers above stop `UPDATE`/`DELETE`/`TRUNCATE` *through Wardyn's schema*, and the role split hardens that
  against the app role.

> [!WARNING]
> Neither binds a **table owner or superuser**, who can `ALTER TABLE … DISABLE TRIGGER` and rewrite a row —
> the residual `0007_audit_least_privilege.sql` states plainly.

- The role-split check that reports this posture at boot (`AuditDDLProtected`) counts SEVEN ways to bypass, not two:
  - membership in a superuser role, or in one that can gain a superuser's access (`pg_execute_server_program`,
    `pg_read_server_files`, `pg_write_server_files`, or `CREATEROLE` before PostgreSQL 16),
  - membership in the owner role of `audit_events`, any of its partitions or its bookkeeping tables,
  - the **`TRIGGER` privilege** on any of those,
  - ownership of a function in its schema or run by its triggers, which the owner can alter, or drop along with the
    triggers that run it,
  - the **`CREATE` privilege** on that schema, where migrations look up what they call (PostgreSQL 14 and earlier
    grant it on `public` to every role, and a database upgraded from one can keep that grant),
  - a `SECURITY DEFINER` function there without a `search_path` that ends in `pg_temp`, whose caller then chooses
    where it looks names up,
  - and — on PostgreSQL 15 and later, where it is GRANTable to a non-superuser — the **`SET` privilege on the
    `session_replication_role` parameter**, which silences every simply-enabled trigger for the session without
    touching DDL at all.
- A role's rights are read for every role the app role, or the role its connection signed in as, can `SET ROLE`
  into, not just the connecting one.
- `GRANT some_admin_role TO app_role`, the ordinary managed-Postgres migration shape, leaves `app_role` with
  `rolsuper = false` while it can still `SET ROLE` and `ALTER TABLE … DISABLE TRIGGER`, and the chain is followed to
  any depth whether or not the role `INHERIT`s.
- Membership in `pg_write_all_data` is deliberately **not** counted: it confers `INSERT`/`UPDATE`/`DELETE`, but the
  append-only guard on `audit_events` is a trigger rather than a privilege and still refuses both.
  - Its bookkeeping tables `audit_partition_meta` and `audit_chain_anchors` have no such trigger, so such a member can rewrite the retention policy unreported.
- Counting it would understate the posture just as badly as missing a superuser overstates it.
- The third is the quiet one —
  - a role granted `TRIGGER` cannot drop the shipped guards, but it can add a row-level BEFORE INSERT trigger of its
    own and rewrite the row on the way in,
  - minting records that say whatever it likes while every shipped guard is still armed.
- Name order is **not** what makes that work:
  - a trigger sorting *after* `audit_events_chain` (same-event row triggers fire in name order) runs last and can
    overwrite `prev_hash`/`row_hash` directly,
  - but one sorting *before* it is easier still — it rewrites `NEW` and the shipped chain trigger then hashes the
    forgery for it.
- Either way the stored row is self-consistent and the verify sweep reports clean, which is why the boot check now
  refuses to start over ANY foreign row-level BEFORE INSERT trigger on this table.
- So a deploy that grants `TRIGGER` back is reported as NOT protected.

- **The last leg needs no DDL at all.**
  - `SET session_replication_role = 'replica'` silences every trigger left at the ordinary `tgenabled='O'` for the
    session, so a role holding nothing but `INSERT` can append a row past all three guards above — unchained,
    unrewritten by the chain trigger —
    - checked only on PostgreSQL 15 and later, where `has_parameter_privilege` exists and the `SET` privilege on the
      parameter is itself GRANTable to a non-superuser (`AuditDDLBypassRoutes`,
      [`internal/db/db_audit_ddl.go`](../internal/db/db_audit_ddl.go));
    - on an older server only a superuser can set the GUC, so leg one already covers it.
  - It is why `ENABLE ALWAYS` (`tgenabled='A'`, which fires regardless of replication role — see "A trigger you have
    hardened…" above) is the documented hardening rather than an edge case.
  - Failing any of these legs is reported at boot as NOT protected, with the remediation logged verbatim:
    - `wardynd: WARDYN_PG_MIGRATE_DSN is set but the app role (WARDYN_PG_DSN) can still reach past audit_events'
      append-only guard by the route(s) named here — DDL protection is NOT in effect; connect wardynd as a distinct
      role that holds only INSERT/SELECT on audit_events and none of these`, followed by a `bypass_routes=[…]`
      attribute naming which of them fired ([`cmd/wardynd/boot_deps.go`](../cmd/wardynd/boot_deps.go)'s
      `connectAndMigrate`).

- **The app role's grant set does not grow to keep the chain working.**
  - `INSERT` and `SELECT` on `audit_events` is still the whole of it.
  - The chain trigger allocates the row's `seq` itself (so position and chain link are one decision — see the
    serialization paragraph below), which is a privileged operation the identity default never was,
    - so the trigger runs `SECURITY DEFINER` (`0057_audit_chain_security_definer.sql`):
    - the sequence read happens as the *owner*, not as whoever inserted.
  - Nothing is widened for the app role — a trigger function cannot be called directly — and a split-role deploy needs
    no new `GRANT`.
  - Because it runs with elevated rights it resolves no name through a search_path it does not control:
    - every table and function it touches is **schema-qualified to the schema Wardyn was migrated into**, read from
      the catalog when the migration applies,
    - and its pinned `search_path` ends in `pg_temp` so the session temporary schema is searched last rather than
      first (`0058_audit_chain_schema_qualified.sql`).
  - That is what keeps the chain working on an install whose objects are not in `public`, and what stops a caller
    shadowing `audit_events` with a temp table of their own to choose their row's `prev_hash`.
  - Migration `0047_audit_hash_chain.sql` does not close that hole; it makes a single use of it **visible**.
  - Every row written from `0047` onward carries two hex columns:

```
row_hash = SHA-256( prev_hash || canonical(id, time, run_id, actor_type,
                                           actor, action, target, outcome,
                                           source_ip, data) )
```

- That is format 1, and it is how every row from before 0.11.0 is hashed.
- A row written by 0.11.0 or later is format 2: the hash also covers a salt Postgres makes for that row, `hash_salt`. Its input is `prev_hash` followed by the JSON array `["v2", hash_salt, id, time_us, run_id, actor_type, actor, action, target, outcome, source_ip, data]` as text, where `time_us` is the time in microseconds since the epoch.
- The row's `hash_format` column says which: `1` or `2`. A row of any other format never verifies.

- `prev_hash` is the previous row's `row_hash`, so the log is a linked list where each row commits to everything
  before it.
- Both are computed **inside Postgres**, in the `audit_events` `BEFORE INSERT` trigger — not by the writer — so no
  caller (the sandbox-facing paths included) can choose them.

- **What it gives you.**
  - Edit one row and its stored `row_hash` no longer matches its contents; delete one and its neighbours' links no
    longer meet.
  - Either shows up as an exact `seq` and a reason.

> [!WARNING]
> **What it does not give you.** Tamper-**evidence**, not tamper-proofness.

- Someone who can rewrite one row can usually rewrite every row after it and re-chain the lot.
- A re-chained tail verifies perfectly clean, and truncating the newest rows leaves a shorter, valid chain (the
  high-water mark below catches it, unless it is rewritten too).
- The defence against both is **off-box**: every event **whose Postgres write succeeded** carries its
  `prev_hash`/`row_hash` onto the audit sink stream (`WARDYN_AUDIT_SINKS`, any sink but `otlp`), so a SIEM holds
  head hashes Wardyn cannot later disown.
- That comparison, not the sweep, is the control.
- A sink's `redact` block never touches `prev_hash`, `row_hash`, `id` or `seq`, so the comparison holds on a redacted JSON sink. See [Export redaction](ENV.md#export-redaction-redact).
- The qualifier is load-bearing, because the hashes are computed by the write itself.
- An event written while Postgres is down still reaches your sinks, but unchained, and the drain does not re-stream
  it — see "A failed Postgres write falls back to a local spool, under conditions" above.
- Signed checkpoints and receipts are the next rung: see [Signed checkpoints and receipts](#signed-checkpoints-and-receipts).

**Verifying.** Operator-invoked, never automatic:

```bash
curl -H "authorization: Bearer $WARDYN_ADMIN_TOKEN" \
     https://wardyn.example.com/api/v1/audit/chain/verify
```

```json
{"ok": true, "checked": 41233, "legacy": 902, "first_seq": 903,
 "head_seq": 42135, "head_hash": "9f2c…"}
```

- `wardynd` deliberately does **not** verify at boot — the sweep re-hashes every chained row.
- Run it from cron and alert on `ok: false`: a broken chain answers **200** with `ok: false`, `broken_seq` and
  `reason` (the sweep succeeded; it found something), while `5xx` means the sweep could not run.
- `head_hash` is the value to diff against your SIEM's copy.

- **One sweep at a time.**
  - The audit log shrinks only by the partition drop, a month at a time and off by default (see [Audit retention](#audit-retention-the-attested-partition-drop)), so this is the endpoint whose cost only rises until a drop.
  - And a retrying client or an overlapping cron would otherwise turn one operator action into several full re-hash
    passes, each holding a database connection.
  - A request that arrives while a sweep is running is refused with **429** and a `Retry-After`; it is not queued.
  - Point your cron at a single caller and let a 429 mean "the answer you want is already being computed".
  - There is deliberately no server-side time limit on a sweep.
  - A fixed one would cap how large a log can be verified at all.
  - So the bound is your client's: the sweep is walked in pages and stops between them when the caller goes away.

### Signed checkpoints and receipts

A rewrite by someone who holds the database can be re-chained, so the chain alone proves nothing against them. A checkpoint is a signature over the newest rows' hashes, made with a key the database cannot read, so rows re-chained under a checkpoint that is still stored no longer match it. If the newest checkpoints are deleted too, only their off-box copies show it.

- **The key.** The boot key `wardyn-audit-receipt-key` (Ed25519) is made on first start, held in `secrets` and sealed by the age key like the other boot keys. A row that cannot be decrypted or parsed is never replaced with a new key.
- **The interval.** Every `WARDYN_AUDIT_CHECKPOINT_INTERVAL` (default `1m`) one replica signs up to 10,000 new chained rows, more than one checkpoint in a tick when there are more. Nothing is signed while nothing new was logged. `0` turns signing off; 1s to 9s refuses to boot.
- **Each checkpoint** is logged as `audit.checkpoint.create` and the whole signed statement goes to every audit sink but `otlp`, which sends no row data and no hashes: an install with only that sink keeps no off-box copy to compare, so add a `file`, `webhook` or `syslog` one. A SIEM that keeps it holds a head hash and a signature Wardyn cannot later disown. The statement chains to the previous one through `prev`, so a checkpoint removed from between two others shows.
- **What needs the off-box copy.** Someone who can delete checkpoints can remove the newest ones, re-chain the rows they covered, and have wardynd sign the rewritten rows. The on-box checks and every later receipt then pass. Compare the `audit.checkpoint.create` statements your sink kept with the stored ones: an earlier statement that is missing, or a different one over the same rows, is the evidence.
- **The latch.** The signer reads the newest stored checkpoint before each one. If a row in the range fails its hash link (`chain_break`), or the newest checkpoint is not signed by a key this install holds (`foreign_row`), it stops signing until `wardynd` restarts and logs one ERROR line. It writes no audit row, since the log is the thing in doubt. Watch the metrics under [Monitoring](operations/monitoring.md).
- **After `-retire-previous`.** A checkpoint signed by the retired key that is already the newest at the signer's first read after start is chained to. One that appears later raises `foreign_row` and starts a new genesis at the chain head, without latching.
- **A restart before the first checkpoint** moves the start: the first checkpoint begins after the chain head the signer read at its first tick.

**Hybrid checkpoints (Ed25519 + ML-DSA-87).** A `wardyn-audit-checkpoint/3` statement names its algorithm set, `ed25519+ml-dsa-87`, inside the signed bytes, and carries two signatures over those same bytes: Ed25519, and ML-DSA-87 (FIPS 204, Go's `crypto/mldsa`). It verifies only when both do. A `checkpoint/2` statement is Ed25519 alone, as before; `checkpoint/1` is still refused.

- **The key.** The hybrid key pairs the Ed25519 key with an ML-DSA-87 key whose seed is a separate boot key, `wardyn-audit-receipt-hybrid-key`. The Ed25519 key's row keeps its earlier format, so an earlier release and a rollback still read it. The hybrid key has its own kid: the first 32 hex characters of SHA-256 over the algorithm set, a zero byte, and the two raw public keys. The first start of this release makes the pair, endorsed by the Ed25519 key you already pinned. A rotation makes a new pair, endorsed by the outgoing key and, once that key has a pair, by the pair's ML-DSA-87 half too.
- **When `/3` is written.** Each replica writes a capability row every 15 seconds (`audit_signer_capabilities`). The signer writes `/3` only while every live replica has a row under a minute old that names the hybrid set, or `none` for a replica that signs nothing. After a `/3`, a tick where the only replicas without such a row have no row at all and started less than a minute ago signs nothing and counts `hybrid_start_wait`, so a starting replica does not cause a `/2`. After 5 such ticks in a row the signer writes `/2` and logs why, so a replica that keeps restarting cannot stall checkpoints. Live replicas are the `wardynd/<version>/<replica>` database sessions. A missing or stale row means not capable, so an earlier-release replica, which writes none, holds `/3` back. An earlier-release replica that does not have a session open when `/3` is written stops signing at the `/3` row with `foreign_row`, as it does for any statement it cannot read.
- **FIPS.** A FIPS replica (`-fips` image, or `GODEBUG=fips140=on`) signs `/2` only and its row names Ed25519. While one is live, every checkpoint is `/2`. It chains onto `/3` rows. Under the FIPS 140-3 module v1.0.0 it cannot check their ML-DSA half, so it checks the Ed25519 half only. `WARDYN_AUDIT_REQUIRE_HYBRID` is refused at boot there.
- **Activation.** By default signing is opportunistic: `/3` while every live replica's capability row is fresh, `/2` otherwise, even after a `/3`. That default never activates the fleet. The fleet is activated only once every replica of this release runs with `WARDYN_AUDIT_REQUIRE_HYBRID=true`: that setting is the barrier. From the first `/3` written after it, no `/2` follows. A strict replica signs nothing while any live replica cannot sign `/3`, or while the capability rows cannot be read. A replica of an earlier release that starts later, or a rollback to one, stops at the first `/3` (`foreign_row`) and writes nothing: it reads the newest checkpoint under the signing lock before it signs, and cannot read a `/3`. So signing stops until every replica runs this release again, and no row is lost: the next `/3` covers them. A replica of this release without the setting can still write a `/2`; `wardyn audit verify --require-hybrid-from` names it a failure. Set the floor to the first `/3` written after activation.
- **`WARDYN_AUDIT_REQUIRE_HYBRID`** (default off): the signer writes no `/2`. While `/3` cannot be written, it signs nothing and counts `hybrid_unavailable`.
- **The key file.** `wardyn audit keys` serves `wardyn-audit-keys/1` while every key is Ed25519, and `wardyn-audit-keys/2` once a hybrid key exists. Each `/2` entry names its `alg_set`, and a hybrid entry carries `public_key_mldsa` and its endorsement. Fetch the new file with `wardyn audit keys --pinned keys.json -o keys2.json`. It writes the file only if every pinned key is unchanged and every new key is a hybrid key endorsed by a pinned key, or that key's Ed25519 half. Once the pinned file holds any hybrid key, retired or not, every new pair's endorsement must also carry the ML-DSA-87 signature of an unretired one (`endorsed_by_hybrid`), whichever Ed25519 key endorsed it, so a forger of an Ed25519 key alone cannot add a pair. When every pinned pair is retired, no new pair can be accepted this way: re-pin out of band. A hybrid key and its Ed25519 half are one key for retirement: either one marked retired retires both, in `wardyn audit verify` and in `--pinned`. `--pinned` refuses a file in which they differ, that lists a kid twice, or that lists two hybrid keys on one Ed25519 key, and `wardyn audit verify` pins nothing from a file with two hybrid keys on one Ed25519 key. A pinned file of Ed25519 keys only (`wardyn-audit-keys/1`) has no ML-DSA key to check against: one extension from it accepts any number of pairs endorsed by a pinned Ed25519 key alone. After a rotation by an earlier release, the next rotation's pair is endorsed by the pair that rotation left behind, unless that pair is retired. Otherwise it exits 1 and names each problem. A pair made by `-retire-previous` is endorsed by the new key, so it fails this check: re-pin it out of band.
- **A downgrade.** A hybrid kid never validates a `/2` (`alg_mismatch`), so the ML-DSA half cannot be stripped off a `/3`. A `/2` signed later by the Ed25519 key alone is not caught by that. `wardyn audit verify --require-hybrid-from <seq>` fails as `hybrid_required` every `/2` that covers that seq or later, and every `/2` after a `/3` in the file. Pass the first seq of the first `/3` you saved off-box. The check reads only the file and the pinned keys. Use it only for checkpoints written after `WARDYN_AUDIT_REQUIRE_HYBRID=true` was set on every replica. Before that, a genuine `/2` can follow a `/3`: a replica of an earlier release or a FIPS replica that joins, a hybrid key that becomes unusable, a capability row that cannot be read, or a replica that takes over a minute from its first database connection to its first capability row (or keeps restarting before it). The flag fails those `/2` checkpoints for good.
- **An older CLI.** A `wardyn audit verify` from before this release fails every `/3` with `bad_statement`, and refuses a keys `/2` file. Update the CLI first. A file holding only `/2` checkpoints and a keys `/1` file verify with either CLI.
- **The announcement row** of a `/3` (`audit.checkpoint.create`) also carries `alg_set`, `public_key_mldsa` and `signature_mldsa`.

**Get a receipt and check it offline.** Pin the keys once, somewhere the control plane cannot change:

```bash
wardyn audit keys -o keys.json
wardyn audit receipt --run <run-id> --wait -o receipt.json
wardyn audit verify receipt.json --keys keys.json; echo $?
```

- `wardyn audit receipt <event-id>...` does the same for named events. A row is receiptable once its checkpoint is signed, about a minute after it is written; `--wait` asks again until then (`409 audit_receipt_pending`; a row the chain never covered is `audit_receipt_unchained`).
- A run's receipt is a page: at most 1,000 events, cut at that cap or at the first row not yet checkpointed. When it ends early the CLI names the next `--after-seq`. Explicit events past a cap get 413. Caps: 10 checkpoints carry their row hashes (at most 100,000 hashes in all), 500 more between them carry only the signed statement so the `prev` chain verifies, and an export page holds 1,000 checkpoints.
- `wardyn audit checkpoints` downloads the signed checkpoints alone. `verify` reports that as "signature checked, inclusion not checked": it shows that each checkpoint in the file is signed and that none is missing between the first and the last, not that a row is in the log. It cannot show that a checkpoint was left off the start or the end of the file: compare the file's last checkpoint with a head you pinned earlier. Only a receipt checks inclusion.
- Both commands need an administrator or `security_admin`. An administrator's receipt carries every field. A `security_admin` gets host detail withheld from some events; they stay linked into the signed list, but their content is unchecked, which is exit 3.
- `verify` never fetches. Exit 0: every receipted row is what was signed. 1: a check failed, with the seq and reason. 2: bad usage, or an unreadable file or keys. 3: nothing failed but some events were withheld; the first line says how many. A complete verified report that could not be written exits 2. A failed check keeps exit 1, and withheld events keep exit 3.
- A receipt that carries a run's policy rows also reports each stamped row's `policy_digest` as `linked` (a verified `run.policy.resolve` or `run.policy.generation` row in the bundle has matching policy content), `unlinked`, or `masked` (the row it would link to is host-masked); `unknown` stamps are never a mismatch. The match is by equal digest only. It does not prove the run was enforced under that policy.

**Check one receipt by hand** (`openssl` 3 and `jq`; no Wardyn code):

```bash
i=0   # the checkpoint
jq -j ".checkpoints[$i].statement" receipt.json > st.txt
jq -r ".checkpoints[$i].signature" receipt.json | base64 -d > sig.bin
jq -r --arg k "$(jq -r .kid st.txt)" '.keys[] | select(.kid==$k and (.retired|not)) | .public_key_pem' keys.json > pub.pem
openssl pkeyutl -verify -pubin -inkey pub.pem -rawin -in st.txt -sigfile sig.bin
# the row hashes fold to the signed digest (prev is "" for the first checkpoint)
d=$(printf %s "$(jq -r .prev st.txt)" | sha256sum | cut -c1-64)
for h in $(jq -r ".checkpoints[$i].row_hashes[]" receipt.json); do d=$(printf %s "$d$h" | sha256sum | cut -c1-64); done
# the seqs: s_0 = sha256("wardyn-audit-seq-digest/1"), then each (seq, hash) pair
s=$(printf %s wardyn-audit-seq-digest/1 | sha256sum | cut -c1-64)
paste -d' ' <(jq -r ".checkpoints[$i].seqs[]" receipt.json) <(jq -r ".checkpoints[$i].row_hashes[]" receipt.json) |
  while read seq h; do s=$(printf '%s%d:%s%d:%s' "$s" ${#seq} "$seq" ${#h} "$h" | sha256sum | cut -c1-64); echo "$s"; done | tail -n1
jq -r '.digest, .seq_digest' st.txt   # must equal $d and the last line above
```

This checks the signature, the two digests and so that each seq belongs to its row hash. It does not recompute a row's `row_hash` from its fields: `wardyn audit verify` does. For a `checkpoint/3`, the `public_key_pem` of the hybrid key is its Ed25519 half, so this checks that half only.

**Rotating the key** is a maintenance mode, not a server start: `wardynd -rotate-audit-receipt-key`, with `-retire-previous` if the key may be stolen. It is [described with the other boot keys](operations/secrets-and-keys.md#the-audit-receipt-key). An old receipt keeps verifying against a saved key file; a retired key's receipts fail `key_retired`.

> [!WARNING]
> **Known limitations.**
> - History before the first checkpoint is covered by the chain, but it is not receiptable one row at a time.
> - After a late forged checkpoint from a retired key, the rows between it and the new genesis are not covered by a receipt.
> - After audit retention drops a month, the rows that shared a signed checkpoint with it are not receiptable: the receipt route refuses them with `audit_receipt_proof_unavailable`.
> - Rows that audit retention drops before they were signed are never covered by a checkpoint; signing resumes at the first retained row.
> - The metrics and the latch are per replica: the replica that signs a tick updates them.
> - A checkpoint is evidence from the moment it is signed. Rows a database owner rewrote before it was signed are signed as rewritten; the off-box copy of earlier statements is the control.

> [!WARNING]
> **A break stays until its rows are dropped.**

- The sweep stops at the first broken row and the log is append-only, so every later sweep reports that same
  `broken_seq` while its partition is retained — no repair, no "acknowledge" cursor.
- `ok: false` is not stored: each sweep walks the rows still retained. Treat the first occurrence as the incident and
  preserve the row range at once. Once retention drops the partition that holds the break, a later sweep can
  report `ok: true` over the history that is left, and that does not clear the incident.

- **After the audit log was partitioned (0.8.6): what verify checks beyond the chain.**
  - The sweep runs in one repeatable-read snapshot and still re-hashes every retained row.
  - It starts from the newest attested retention drop (a `kind = 'drop'` row in `audit_chain_anchors`): the first
    retained row's `prev_hash` must equal the tail hash that drop recorded, and the result reports that drop's last
    `seq` as `anchor_seq`.
  - A removal with no anchor still breaks the chain, and its `reason` now says
    `rows removed without an attested retention drop`.
  - Two checks cover what a chain cannot say about itself.
  - The newest row must be the one `audit_partition_meta` recorded as the high-water mark, so rows removed from the
    **newest** end (which leave a shorter, valid chain) read as `the log was truncated at its tail`.
  - The next append does not clear that.
  - Each new row links to the recorded head, not to the newest row left in the table
    (`0130_audit_chain_head_from_meta`), so the chain then breaks at the first row appended after the removal.
  - And every partition in the expected manifest must still exist unless a drop anchor names it; a range a `split`
    anchor names must exist or be accounted for by a later drop.
  - Someone who can rewrite the table can rewrite the high-water mark and the anchors too: the head hash on your SIEM
    remains the control that catches that.

- **Verifying an exported audit partition by hand.**
  - A partition that is fully behind the high-water mark is *closed*: nothing can be appended to it, so its digest is
    fixed.
  - Export it in the raw archive form, fold it yourself, and compare with the database and the footer:

```bash
wardyn audit export-partition audit_events_p202610 --raw -o p.ndjson   # security_admin; or GET /audit/export?partition=audit_events_p202610&form=raw
# manifest header: a JSON array of strings, jsonb's own text form (", " between elements);
# the ranges are empty strings for an empty partition
header=$(jq -r 'select(.type=="manifest")
  | (if .row_count == 0 then "" else null end) as $e
  | [.partition] + ([.seq_lo, .seq_hi, .recorded_lo_us, .recorded_hi_us] | map($e // tostring)) + [(.row_count | tostring)]
  | "[" + (map(@json) | join(", ")) + "]"' p.ndjson)
d=$(printf %s "$header" | sha256sum | cut -d' ' -f1)                       # d_0
while read -r h; do d=$(printf %s "$d$h" | sha256sum | cut -d' ' -f1); done \
  < <(jq -r 'select(.type=="row") | (.row_hash // .fold_hash)' p.ndjson)   # d_i = sha256(d_(i-1) || row_hash_i)
echo "fold:   $d"
jq -r 'select(.type=="footer") | "footer: " + .digest' p.ndjson
psql -Atc "SELECT 'db:     ' || audit_partition_digest('audit_events_p202610')"
```

- All three must match, and the export must end with its `footer` line (a transfer that stops short is aborted, not
  ended cleanly).
- The fold is over lowercase hex text, in `seq` order: `d_0 = sha256(header)` and
  `d_i = sha256(d_(i-1) || row_hash_i)`, which holds in constant memory however large the partition is.
- A row from before the chain began has no `row_hash`; the archive carries the hash it folds as `fold_hash`.
- To check each row, recompute `row_hash` from the archive's own columns as the formula above gives it.
- A format 2 line carries its `hash_format` and `hash_salt` in the raw export, and the formula above then includes the salt. A line whose fields were projected away carries no salt and cannot be recomputed: its stored hash still links the chain and folds into the digest.
- `time_us` is the `time` in microseconds since the epoch, and `data` is the jsonb text exactly as stored (not
  re-encoded), embedded in the array as a JSON value.
- Only a security operator may export a partition; anyone else gets an empty export, and `?partition=` with any other
  filter is refused (`audit_export_partition_filter`).
- The readable form (`form=readable`, the default) gives the same rows in the audit feed's own event shape.
- A `security_admin`'s export withholds host detail: such a row carries `redacted_fields` and stored hashes, so the
  fold and links verify, and `redacted_rows` in the footer counts them. Report their content apart, as not verifiable
  at that tier; a super admin's export re-hashes in full. Cross-check that the marker appears only on the actions
  [AUDIT-ACTIONS.md](AUDIT-ACTIONS.md#host-detail-below-the-super-admin-tier) lists, that each row's
  `redacted_fields` names only that action's withheld fields, and that the marked rows number `redacted_rows`.
- Withheld is not hidden from a reader who can guess the value: the stored hashes take no key, so a candidate value can be checked against a marked row ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md#host-detail-below-the-super-admin-tier)).

- **Rows written before the upgrade** keep `NULL` hashes, are reported as `legacy`, and are never a failure.
  - There is no backfill, on purpose: hashes computed after the fact by the same process that could have altered the
    rows prove nothing, and writing them would mean `UPDATE`-ing the append-only table.
  - The chain starts at the first row inserted after the migration.

- **A hashless row is legacy only BELOW the chain.**
  - `legacy` counts the unhashed PREFIX.
  - A row with no `row_hash` that sits *after* the chain has started did not predate the migration.
  - It was written with the chain trigger dropped, disabled, or bypassed — so the sweep reports it as the break, at
    its own `seq`, instead of counting it.
  - Without that rule an actor who dropped the trigger could append rows the chain neither covered nor mentioned while
    `ok` stayed `true`.
  - One blind spot remains, stated plainly.
  - `seq` gaps *below* the first chained row (a rolled-back insert burns a `seq`) can still hold a hashless forgery
    that no rule here can tell from a legacy row — only your off-box copy can.

- **Writers are serialized, and the link is correct for a writer at `READ
  COMMITTED`.**
  - The chain link and the row's `seq` are allocated together under one advisory lock held inside the insert trigger
    (`0056_audit_chain_serialize.sql`, redefined by `0057`).
  - So a direct `INSERT` from `psql`, a seed script or any future code path takes its place in line instead of racing
    a concurrent Wardyn write between reading the head and writing its own row.
  - Before that, two writers could chain to the same head and the sweep reported a **tamper that never happened** —
    permanently, per the latch above.

- **What the lock does not decide is which head you read.**
  - The trigger's head lookup is an ordinary `SELECT`, running in the CALLER's transaction, so it sees what that
    transaction's snapshot sees.
  - Under `READ COMMITTED` — Postgres's default, and the level every in-tree writer PINS on its own transaction rather
    than inheriting — that statement takes a fresh snapshot after the lock is acquired.
  - So the head it finds is the row the previous writer just committed and the link is right.
  - A writer whose snapshot was fixed EARLIER (`REPEATABLE READ` or `SERIALIZABLE`, begun before that commit landed)
    still takes its place in line and still gets a correct `seq`.
  - And it still chains onto the stale head its snapshot can see.
  - Two rows then carry the same `prev_hash`, and the sweep reports *"a row was deleted or reordered"* at the second
    of them, permanently, with nothing having been tampered with.

> [!WARNING]
> **An external writer to `audit_events` must use `READ COMMITTED`.**

- Nothing in the database enforces that: there is no row conflict for Postgres to raise a serialization failure over,
  so a `REPEATABLE READ` insert succeeds quietly.
- The GUC that decides this is `default_transaction_isolation`, and it is `USERSET`: any role can set it per session,
  per role (`ALTER ROLE ... SET`) or per database (`ALTER DATABASE ... SET`) with no superuser involved.
- Wardyn's own writers are unaffected.
- `store.InsertAuditEvent`, the broker's mint transaction and the boot chain canary each pin `READ COMMITTED` on their
  own transaction, and a transaction-level isolation level overrides the GUC — so this rule binds writers Wardyn does
  not know about.
- wardynd reads the setting at boot and, when it is anything but `read committed`, logs at ERROR with the statement to
  run: `ALTER DATABASE <db> SET default_transaction_isolation =
  'read committed'` (or the matching `ALTER ROLE`).
- It reports rather than refuses, and it reads the setting on whichever connection ran the migrations.
- In a split-DSN deployment that is the MIGRATE role, so a clean line there is not a promise about the role the serving
  pool uses.

- Two costs:
  - that isolation rule (and the `default_transaction_isolation` default it is read from),
  - and a session that holds a transaction open after inserting into `audit_events` blocks every other audit append
    until it commits or rolls back —
  - so do not leave an interactive `psql` transaction sitting on that table.

- **The lever is `default_transaction_isolation`, a `user`-context GUC** — settable by any role, per role or per
  database, no superuser involved.
  - wardynd checks it on every boot (`reportTransactionIsolation`, [`internal/db/db.go`](../internal/db/db.go)) and,
    when it reads anything other than `read committed`, logs an ERROR naming the value and the fix —
    - `ALTER DATABASE <db> SET default_transaction_isolation
      = 'read committed'` (or the matching `ALTER ROLE`) — without refusing to start:
    - Wardyn's own writers pin `READ COMMITTED` on their own transaction (`store.InsertAuditEvent`'s `Begin`,
      [`internal/store/store.go`](../internal/store/store.go); a transaction-level isolation level overrides the GUC)
      and are unaffected either way,
    - so this is a posture to report for an EXTERNAL writer this package cannot see, not a defect to boot-refuse over
      ([`internal/db/db.go`](../internal/db/db.go)).

### Retention, erasure and GDPR — a residual, not a solved problem

The append-only guarantee above has one exception since 0.8.6: an attested, digest-checked drop of the oldest
closed monthly partition past a retention window you set ([Audit retention](#audit-retention-the-attested-partition-drop)).
Nothing else deletes an audit row: no size cap, no per-row, per-actor or per-run delete. A deliberate integrity
choice, but it means **retention is forever by default and there is no erasure
lever today**. Concretely:

- `Actor` ([`internal/types/types.go`](../internal/types/types.go)'s `AuditEvent`) is personal data — an OIDC
  `sub` or email, on every human-attributed row, forever.
- `Data` (`json.RawMessage`) can carry a human-typed value verbatim.
  - The secret-masking registry only redacts values it minted or that were explicitly registered
    (`internal/secretmask`).
  - A credential a human *pastes* into a recorded terminal or types into a run's task field is stored — and
    replayable — in the clear, with no per-value redaction path (same gap for recordings).
- There is no `DELETE`/erasure endpoint for a single audit row, a single actor's
  rows, or a single run's rows. Migration `0001_init.sql`'s row-level trigger and
  `0004_audit_truncate_guard.sql`'s statement-level trigger make this true at the
  database layer, so there is no admin-surface workaround either.
- A held push's complete review-matched path list is kept the same way.
  - Its `push_content` approval names ten paths;
    - migration `0085_push_content_paths` keeps the rest, one row per approval, bounded at 10,000 paths or 1 MiB of
      path text (`truncated: true` past either),
    - verified against the approval's `paths_total` and `paths_digest` before it is written, and refused UPDATE,
      DELETE and TRUNCATE by its own triggers.
  - A run keeps at most 32 such lists.
  - The run's audit trail records each as a small chained `approval.push_paths.record` row carrying the list's
    SHA-256 (`stored_list_digest`);
    - `GET /api/v1/audit/export` inlines the stored list into that row as it streams, so the audit log and its SIEM
      sinks never carry a megabyte row,
    - and an exported list that no longer hashes to the chained digest was altered in the table
      ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).
  - `GET /api/v1/approvals/{id}/paths` reads the list back to whoever may see the approval — the run's owner, an
    admin or a `security_admin` — whatever state the run ended in.
  - The route answers every `push_content` approval: one raised by a previous-release proxy, which sent no list,
    answers with the ten paths its scope names and `truncated: true` when more matched.
- **An export that cannot be finished never looks finished.**
  - If `GET /api/v1/audit/export` cannot read the audit store (or a held push's path list) before it has written
    anything, it answers `503` with a JSON error (`audit_export_read_failed`) and nothing else.
  - If the failure comes after the first rows were sent, the `200` is already committed.
  - So wardynd aborts the response: the connection is cut without a clean end of stream, and a client sees a read
    error.
  - `curl --fail` exits `18` (partial file) or `56` (receive error); a Go client's body read returns
    `unexpected EOF`.
  - A complete export ends cleanly and its format is unchanged.
  - A retention drop that commits while an export runs ends it the same way: wardynd reads the retention mark before the first page and again after every page, so a page read after a drop is never passed off as the whole trail.
  - Treat any non-clean end as an incomplete export and re-run it.
  - A reverse proxy that buffers whole responses can hide the abort from its own client, so export directly or
    through a proxy that streams.
  - A member whose ownership of the requested `run_id` cannot be checked gets `503` (`audit_scope_unavailable`), not
    an empty export; a run that is not theirs or does not exist still answers the same empty `200`.
  - Below the security tier both `GET /audit` and the export leave out the name of an organisation's `shared` component
    secret; `admin` and `security_admin` receive the rows as recorded ([Custom components](operations/custom-components.md#custom-components)).
  - Below a super admin both reads also withhold host detail, such as a drive's host root, named in `redacted_fields`;
    sinks keep the whole row ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md#host-detail-below-the-super-admin-tier)).

- **This is asymmetric with session recordings**, which have the retention lever audit lacks:
  `WARDYN_RECORDING_RETENTION_DAYS` ([ENV.md](ENV.md#wardyn_recording_retention_days)) age-deletes stored PTY casts, defaulting to
  keep-forever but operator-settable, and each sweep that removes anything emits its own `recording.retention.sweep`
  audit event. Run history (runs, their approvals and usage) is kept forever unless
  `WARDYN_RUN_HISTORY_RETENTION_DAYS` ([ENV.md](ENV.md#wardyn_run_history_retention_days)) is set.
  - Under a "right to erasure" obligation on data an audit row could contain, the honest answer is: **you cannot
    selectively erase it, and the fix that exists for recordings does not exist here.**
  - The partition drop (0.8.6) is the retention half of the real fix, and it removes whole months, never one person's
    rows.
  - The crypto-shredding half, which makes one person's fields unreadable while the chain still verifies, is
    [below](#erasing-a-person), for the rows written after `WARDYN_AUDIT_SEAL=fields` is on.

### Audit retention: the attested partition drop

- Since 0.8.6 the audit log is a monthly-partitioned table, and the oldest closed partition can be removed once it is
  older than a retention window, through one database function that leaves evidence.
- Retention is **off by default** (`WARDYN_AUDIT_RETENTION_DAYS` is `0`, keep forever) and nothing is dropped unless
  an operator drops it or you turn on the unattested autodrop.

**The policy.** `WARDYN_AUDIT_RETENTION_DAYS` is recorded at every boot through the database function
`audit_retention_set_policy`; the app role has no write privilege on the table that holds it. The database decides what
takes effect when, from its own clock:

- an **increase** (a longer window, or any window to `0`, forever) applies at once;
- a **decrease** (a shorter window, and `0` to any finite value) takes effect **30 days after the boot that first saw
  it**.
  - The pending value and its date are stored, so a restart never moves the date, and setting the same value at
    every boot for 29 days leaves it where it was.
  - Restating the current value withdraws a pending decrease.
  - `GET /audit/retention` shows a decrease as pending only until its date. After that the new window is the effective one, though the sweeper may not yet have rewritten the stored row.
- every call that records a change writes an `audit.retention.set` audit row.

Set the same value on every replica. `GET /audit/retention` (`wardyn audit retention`) shows the effective and the
pending policy.

- **What a drop checks.**
  - `audit_retention_drop(partition, digest, actor, actor_type)` removes a partition only if it is the oldest retained,
    - is closed (nothing can be appended to it any more),
    - is past the effective window,
    - and holds no row of a run that is still live (a `QUEUED`, `PENDING`, `STARTING`, `RUNNING` or
      `WAITING_FOR_CONFIRMATION` run: revocation reads its `credential.mint` rows, and its provenance is its own audit
      trail).
  - It then recomputes the partition's digest and refuses unless it equals the one you supplied.
  - In one transaction it then writes the chained `audit.retention.partition_dropped` event,
    - the `audit_chain_anchors` row (partition, `seq` range, row count, digest, the dropped tail's last `row_hash`, who
      dropped it, and the event's `seq`),
    - takes the partition out of the expected manifest, and detaches and drops it.
  - A crash leaves all of it or none.
  - The scan of the partition runs before the chain lock is taken, so audit writers wait only for the drop itself;
    - the detach needs a brief exclusive lock on the audit table and waits at most 5 seconds for it,
    - so a long audit read (or a running chain verify) can make a drop fail with `audit_retention_drop_failed` and
      nothing changed: retry.
    - any other `audit_retention_drop_failed` (`500`) means wardynd cannot tell whether the drop committed: read
      `GET /api/v1/audit/retention` first, and retry only if the partition is still listed.
  - `GET /audit/chain/verify` then starts from that anchor and still re-hashes every retained row; a partition removed
    any other way fails verify.

**Runbook: export, check, drop.**

```bash
wardyn audit retention                                              # which partition is the oldest, and is it droppable now
wardyn audit export-partition audit_events_p202601 --raw -o p.ndjson   # the archive: keep it where your records policy says
tail -n1 p.ndjson                                                   # the footer: its digest
# check the archive (see "Verifying an exported audit partition by hand", above): recompute every row hash and the fold
# (a line with its fields projected away cannot be recomputed; check its link and the fold only)
wardyn audit retention drop audit_events_p202601 --digest <digest from the footer>
curl -fsS -H "Authorization: Bearer $WARDYN_TOKEN" "$WARDYN_URL/api/v1/audit/chain/verify"   # ok, with anchor_seq at the drop
```

- `POST /audit/retention/drop` takes `{"partition": "...", "digest": "..."}`.
- Who may drop: one `security_admin` (or an admin) acting alone, with the 30-day cooldown on decreases as the brake.
- The route is on the security tier, and every refusal is a `409` with its own `reason` and an `authz.denied` row
  (below): `audit_retention_not_oldest`, `audit_retention_not_closed`, `audit_retention_inside_window` (also while
  retention is forever), `audit_retention_live_run`, `audit_retention_digest_mismatch`.
- A caller whose actor name is `wardynd` (the retention sweeper's name) is refused `403` `audit_retention_actor_reserved`, audited the same way.
- An unknown partition is `404` (`audit_partition_not_found`).
- `GET /audit/retention` lists every partition with its row count, state (`closed`, `open` or `future`) and whether a
  drop would take it now; for one it would refuse, `refusal` is the reason it would refuse with.
- The two answers are the same function's, so they cannot disagree.
- The row counts are exact: the call counts every retained partition in turn, so its cost grows with the total rows
  retained and with the number of partitions.

- **Pre-0.8.6 history** sits in one legacy partition that ends at the upgrade.
  - It becomes droppable once the upgrade itself is older than the window, and it is dropped whole;
    `wardynd -audit-split-legacy` splits it into ranges that drop one at a time (see "Split the pre-0.8.6 audit
    history", below).
  - An empty partition drops too and records a row count of `0`; verify anchors on the newest drop that removed rows.

- **Autodrop (`WARDYN_AUDIT_RETENTION_AUTODROP`, off by default).**
  - With it on, the sweeper leader drops each eligible oldest partition itself, as the system actor (`wardynd`),
    computing the digest in the database.
  - It is **unattested**: nobody checked an export first, and the event says `attested: false`.
  - It still writes the chained event and the anchor and verify still passes, and it obeys every rule above: nothing
    inside the window, nothing holding a live run's rows, nothing while the flag is off.
  - Turn it on only if your records schedule does not require an exported archive.

- **Keeping months ahead.**
  - `audit_ensure_partitions(12)` runs at every boot, before the listener, and daily on the sweeper leader (so with
    several replicas exactly one runs it).
  - An audit write into a month with no partition fails and waits in the spool until one exists.
  - So `wardyn_audit_partitions_ahead` (months past the current one with an attached partition, up to the first gap) is exported on `/metrics`,
    and `/setup/status` carries an `audit_partitions` warning below 3.
  - A warning that stays means the leader sweeper is not running or cannot reach the database.
  - The catch-up is bounded by the distance to the latest audit row, not by the look-ahead. A database clock excursion far into the future that landed one row makes the next ensure create one empty partition per month up to that row's month, plus the look-ahead.
  - A clock set to year 2200 for one append is about 2,100 partitions. Repair is by hand, by the database owner: the lever is the database clock or table ownership, as before.

- **Privileges.**
  - `audit_retention_drop`, `audit_retention_set_policy` and the two read helpers are owned by the migrator, run as
    it.
  - And they are granted to the roles that can `EXECUTE` `audit_append` (a role added later needs the same grant: see
    the upgrade note), never to `PUBLIC`.
  - A role with nothing but `CONNECT` gets `permission denied for function`, and the app role gets `permission denied`
    on a direct `UPDATE` of the policy or an `INSERT` into the anchors.
  - Boot reports any `PUBLIC` `EXECUTE` on them next to the audit-function posture line.

#### Split the pre-0.8.6 audit history

- All the history from before the upgrade sits in one partition, `audit_events_legacy`, so by default none of it can
  be dropped until the upgrade itself is older than the window.
- `wardynd -audit-split-legacy` splits it into one range per month of the rows' own time, each of which ordinary
  retention drops on its own schedule.
- It is one-way and offline: **take a dump first.**

```sh
# 1. Dump the database (pg_dump, or your platform's snapshot). The tool drops the legacy table once its copies are proved.
# 2. Stop every writer: scale the Deployment to zero. The chart's Recreate strategy does this on an upgrade; a manual run needs it.
kubectl -n wardyn scale deploy/wardyn --replicas=0
# 3. Run it once from the same image, on the migrator's DSN (WARDYN_PG_MIGRATE_DSN when you split roles).
wardynd -audit-split-legacy
# 4. Scale back up, then check the chain and the ranges.
curl -fsS -H "Authorization: Bearer $WARDYN_TOKEN" "$WARDYN_URL/api/v1/audit/chain/verify"
wardyn audit retention                                              # the legacy ranges, oldest first, with the same eligibility as any partition
```

- It refuses, exiting `3` and naming the reason, and changes nothing, in these cases:
  - another session holds the single-instance lock (it names the holder); any other client is connected to the
    database, lock or no lock (a replica started with `WARDYN_HA` never takes the lock);
  - the connected role does not own the audit tables (`audit_split_not_migrator`: the app role cannot attach a
    partition or write an anchor, and the tool never falls back to another connection);
  - the log is not partitioned yet (`audit_split_not_partitioned`: run `-migrate-only` first); there is no legacy
    partition left (`audit_split_no_legacy_partition`: it was already split or dropped) or it is empty;
  - the chain does not verify before the split (`audit_split_chain_broken`: fix that first); or a table named for a
    range already exists.
- It exits `1` when the split fails, and then the log is exactly as it was: the whole split is one transaction.
- The time bound is `WARDYN_MIGRATE_TIMEOUT` (default 5 minutes); raise it for a large log, as the split copies every
  legacy row once and builds its indexes.

- **How the ranges are chosen.**
  - A range is not a month of `time`.
  - A spool replay writes an old `time` late, so a month cut by `time` would be scattered through the chain and
    dropping it would remove interior links.
  - Instead the tool walks the rows in `seq` order, keeps the running maximum of `time`, and starts a new range where
    that maximum first crosses into a new UTC month.
  - Each row's new `recorded_at` is the running maximum, never later than the instant before the upgrade.
  - So every range is an unbroken run of `seq`, the ranges are in order, and each range's largest `recorded_at` is the
    largest `time` it holds, which is what its retention eligibility reads.
  - `row_hash` does not cover `recorded_at`, so no hash changes.
  - The ranges are named `audit_events_legacy_<YYYYMM>` and written to the expected partition manifest, with one
    `kind='split'` anchor each (its row count, `seq` range and digest). They replace the manifest's `audit_events_legacy`
    entry, which migration `0140_audit_legacy_manifest` seeds unless an anchor attests its split or drop, so that
    verify reports the partition missing if it is ever removed without an attested drop, even when it held only
    pre-chain rows; an attested drop of the whole partition removes the entry.

- **What it proves before it commits.**
  - For every range, the digest `audit_partition_digest` computes over the copy equals the fold over the source rows,
    and every column but `recorded_at` matches the source row for row.
  - Then the legacy table is dropped and the chain is verified again inside the same transaction, and it must inspect
    exactly the rows it inspected before (the same checked and legacy counts).
  - Matching digests prove the copy; contiguity in `seq` order is what makes a range safe to remove, and the tool
    checks it as well.
  - Afterwards the oldest range drops through `audit_retention_drop` like any partition, and verify then starts from
    that drop's anchor.

### Erasing a person

`POST /api/v1/people/{principal}/erasure` (security tier; `wardyn person erase`)
erases one person's retained records by explicit scope, in one audited act
(`person.erasure`). The body names the scopes, a non-empty list of:

| Scope | What it erases |
|---|---|
| `mask_copies` | the masking manifests of the runs the person created, after their live attaches, SSH shells and relays are fenced |
| `run_outputs` | the stored output of those runs (404 `run_output_erased` afterwards, on every replica and after a restart) |
| `recordings` | their session recordings and `source: "recording"` output rows, with durable per-run fences against later writes; direct stdout and pane snapshots retain their independent `run_outputs` scope |
| `run_tasks` | the task text, title, description, correlation ID, client and environment of the runs the person created, the correlation ID, operation key and call hash of those runs' MCP call send records, the launch intents of those runs, the answers kept for their `POST /runs` idempotency keys, those runs' extra container commands, the reason and emails of the support grants the person asked for or owns, and the person's repeating schedules |
| `components` | the components the person saved, the launch intents of their runs, and what each run's snapshot of one they defined says about it; the run keeps a content-free row, which is what a revived run is checked against. A finished run's resolved policy and grants keep the hosts and secret names the run used, as for any other policy, and so do its `run.env_secret.resolve`, `run.file_secret.resolve`, `secret.read` and `run.policy.resolve` rows |
| `run_setups` | the person's own run templates and every revision of them, the launch intents of their runs, their group template-manager grants, and their name as the author of shared templates, revisions, grants and launch presets, which stay without it |
| `runner_pools` | the person's own user pools, deleted as their own delete would, their name on every pool row of theirs, and their stored preferences (the pool they default to, their last view); their runners stay |
| `member_drives` | the drives the person created for themselves, each deleted with its files as their own delete would, and the macOS VM machines they kept, each deleted as their own delete would (`kept_machines` in the row's detail); a drive or machine a run still holds, or whose Mac is away, stays and fails the scope, naming it. So does a Linux VM snapshot of theirs that a runner may still hold. A team drive the person made stays for its unit (`kept_team_drives`), unless they had already asked for its delete, which the scope then finishes |
| `audit_personal_fields` | the person's audit-seal key, every generation: each sealed audit field of theirs reads `[erased]` everywhere it was copied, and the chain still verifies; the approvals they decided keep their state but lose the person's name and the reason they typed; the approvals raised in their runs lose the MCP call's operation key; while one of their runs holds two waiting approvals of one call that differ only by that key, this scope fails and a retry finishes it once either is decided or the run ends; a file download they asked for names `erased` as who asked, and while it waits no person can decide it; this scope also fails while that run holds a waiting download of the same file that already names `erased`, and a retry finishes it the same way; an identity unbind's record of them loses the name; a list source's author and last changer too |
| `credentials` | the person's stored credentials, their encryption key and provider connection-change records (also erased by `DELETE /people/{principal}/credentials`), their delegated tokens, the Azure DevOps token rows of their runs that are revoked or past their expiry, and the person's repeating schedules |

- The scopes run in the order above whatever order the body lists them: the person's live consumers are fenced first,
  the data they could still reach next, the keys last.
- Every scope is idempotent.
- A scope that fails stops the run: the answer is `500` `erasure_incomplete` with `done` and `remaining`, the
  `person.erasure` row records a `failure` naming each scope's outcome, and a retry with the same scopes finishes the
  rest.
- An Azure DevOps token revoke that did not finish fails `credentials` the same way, with `503`
  `credential_erase_revoke_unfinished`: that scope erased nothing, so the retry can still revoke the token.
- Erasure is reported complete (`200`, `outcome` success) only when every scope asked for finished.
- An email address another identity also holds is never used to match, because it cannot prove whose a record is.
  A record found only by that address keeps it.
- A team drive's files are kept by design: they belong to the drive's groups and portals, so erasing or deprovisioning a person does not remove what their agents wrote to a team drive. See "Team drives".
- No scope reaches runners, invitations or service identities; a [purge](#what-a-purge-removes) does, but a retired
  service identity keeps its last sponsor.
- Erasure does not revoke the person's `wdn_` API tokens; use `POST /api/v1/people/{principal}/tokens/revoke` (security tier).
- These records keep a person's name or address after every scope, on purpose. No scope removes them, and Wardyn has no `DELETE /people/{principal}`:
  - `agent_runs.created_by` stays on every run the person created. The scopes blank a run's task, title, description, correlation ID, client and environment, not its owner, which the run's access check and its 404 for others rest on.
  - `run_support_grants.helper` stays on every grant the person asked for. `run_tasks` blanks a grant's reason and emails; its run, doors, times and end reason stay.
  - `mcp_call_sends.owner` stays on the send records of the person's runs. It is the same principal as those runs' `created_by`. `run_tasks` overwrites each record's correlation ID, operation key and call hash; its approval, run and times stay.
  - `approvals.requested_scope` stays on every approval: what was asked about, such as an MCP call's tool and arguments, a host, or a file. `audit_personal_fields` removes an MCP call's operation key from the approvals raised in the person's runs, and names `erased` instead of the person as who asked for a file download.
  - `people` (`principal`, `email`) stays: its unique-email index (`people_email_lower_uniq`) is what stops a second identity taking the address.
  - `principal_identities` (`email_lower`, `scim_user_name`, `scim_external_id`) stays, and a SCIM purge makes it a permanent tombstone so the person cannot be reactivated or sign in again.
  - `ssh_public_keys.principal`, `api_tokens.principal` and `workspaces.owned_by` stay. Reassign a workspace first ([ownership and offboarding](operations/ownership-and-offboarding.md)).
  - The audit `actor` of a row stays in the clear under the default seal (see "Retention, erasure and GDPR").
  - `aws_sso_spent_tokens.owner` names whose AWS sign-in a spent refresh-token fingerprint came from. It holds no
    credential, and the reaper deletes each row 90 days after it was written.
  - `ado_signin_ends.owner` counts the ends of a person's Azure DevOps sign-in, so a run token created on another
    replica across one revokes itself. Deleting it would reset the count to 0 and let such a token stand, as
    `secret_owner_generations` below would. Its `erased_at` tells the run token sweep which refused token records
    an erase kept.
  - `secret_owner_generations` keeps the subject id (below).
- The `credentials` scope's detail counts the token history it deleted, `pats_deleted` and `delegated_deleted` (delegated tokens and
  issuer-portal grants together; the record of which portals a portal person used goes with them, uncounted), and
  `live_left`, the Azure DevOps token rows still live because Azure DevOps has not confirmed them revoked. Run the
  erasure again once they expire to delete them. `run_create_keys_deleted` counts their `POST /runs` idempotency keys.

- **A launch intent (a run's setup, kept for Run again) is erased with every launch whose run insert began before the erase.**
  - A run's insert takes a per-person Postgres lock first, shared and without waiting, and writes the intent in the same transaction.
  - An erase takes it exclusively and waits, so it deletes what earlier launches wrote.
  - A launch that meets a running erase starts with no intent (`run.create` `launch_intent_reason` `erasure_in_progress`).
  - A request decoded before the erase whose insert begins after it commits keeps its intent, as its run row keeps its task.
  - Migration `0171_run_launch_intents` adds the table; a split-role install grants the app role `SELECT, INSERT, DELETE` on it.

- An erasure that names more than one of `run_tasks`, `components` and `run_setups` deletes the launch intents in the first of those steps; the others report `launch_intents: 0`.

- `run_tasks` clears a run's correlation ID, client and environment. The audit sinks on this replica stop adding it at once, the others within 30 seconds, and copies a sink already exported follow that sink's own retention.
- `run_tasks` also overwrites the send records of the person's runs (`mcp_call_sends`), a send less than 24 hours old included, so a later MCP call that one of them would have answered is a new call and needs approval.

- **A credential write that began before the erase never lands behind it.**
  - The `credentials` scope advances the person's erase generation before it lists anything and again after the deletes, so a write that began between the two is refused as well.
  - Every write of a stored credential reads that generation when it begins and is refused if it has moved: `409` `credential_erased_during_write`, nothing saved.
  - A write that begins after the erase lands, so reconnecting works at once.
  - The check is in Postgres, so it holds across wardynd replicas and in store mode (the value is not sent to Vault or Key Vault first).
  - The `credential.erase` row's `write_fence` is `generation`, or `locks_only` for a store that keeps no generation: then only the credential locks hold back a writer.
  - Migration `0156_secret_owner_generations` adds one counter per person; an owner with no row is generation 0, so every existing credential keeps working.
  - The counter holds a number and a time, never a credential, and refuses nothing later.
  - After a person is erased, `secret_owner_generations` still holds their subject id, the counter and the time of its last change; Wardyn never deletes that row.
  - It stays on purpose: deleting it would reset the counter to 0, and a write that began before the erase could land again.
  - Provider connection-change records are removed by the same erase, and a provider purge that was writing them when the erase began finishes first, so none comes back.
  - An older wardynd running beside this one does not check it: finish the upgrade before an erase.

- The `recordings` scope fences each run present in the person's run list, including its bare cast, attach sessions
  and upload parts.
- An upload still streaming when erasure completes cannot recreate one: its final save answers `410`
  `recording_erased`, audited as a failed `recording.upload`.
- Authentication, masking availability, part limits and upload size limits keep their existing refusal priority.
- Reads after erasure return no recording; a reader already opened before erasure may retain bytes, and bytes already
  handed out cannot be revoked.
- Streaming uploads may finish into temporary files or buffers, which are discarded instead of committed.
- A new run ID records normally.

- Before deleting configured recordings, the adapter installs a durable source-specific output fence and removes only
  recording-derived rows.
- An already-open recording reader therefore cannot recreate those rows.
- This fence applies even when recording or output persistence is currently disabled, survives retention and run
  deletion, and preserves independent stdout/pane output.
- The reported recording count covers the currently configured recording store only: disconnected old backends,
  exported files and backups are independent copies.
- A failure after the derived fence leaves the recordings scope incomplete, so retry it rather than treating every
  copy as erased.

- Split migrator/app-role installations grant the app role `SELECT, INSERT, UPDATE` on `run_output_recording_recovery`
  (migration `0135_run_output_recording_recovery`) for the source fence and recovery claims.
- Retain its erased rows with database backups; the absence of a run foreign key deliberately preserves the fence
  after run deletion or identifier reuse.

- **A limit on how many runs one erasure can cover.**
  - The `run_outputs` and `recordings` scopes each take one Postgres advisory lock for every run the person created,
    all in one transaction.
  - Postgres keeps every session's locks in one shared table sized from `max_locks_per_transaction` ×
    `max_connections` (64 × 100 by default).
  - So a person with more runs than that table can take cannot have either scope erased in one call.
  - The order of magnitude is ten thousand runs: on a default Postgres 17, 10,000 advisory locks in one transaction
    succeed and 20,000 fail with `out of shared memory` (SQLSTATE 53200).
  - The scope then fails closed and as a whole.
  - Its transaction rolls back, so no fence or tombstone is written and no row is deleted; the `recordings` scope
    stops before it deletes any recording; the erasure answers `500` `erasure_incomplete`.
  - Nothing is half-erased, and nothing is fenced either.
  - A retry fails the same way until `max_locks_per_transaction` is raised, which needs a Postgres restart: raise it,
    then retry the same scopes.

- The Postgres fence (migration `0133_recording_erasures`) survives retention and replica/process restarts.
- A failed recording store deletion stays owed (migration `0711_recording_erasure_pending`): retention keeps the
  run's tombstone creator, so a retry of the `recordings` scope finds and deletes the recording.
  The upgrade to `0711` takes a fence on a run still kept as owed. A fence whose run an older retention sweep
  wrote with no creator cannot be found by person: delete its recording by hand.
  Stop every older replica before the upgrade, as the chart's `Recreate` rollout does: an older replica's sweep
  blanks the creator, and an erasure it fails records no owed deletion, even after the upgrade.
- The filesystem store syncs its `.erased/<key>.cast` marker before deleting casts and the shared-volume `.log`
  fallback; `<run>.lock` keeps waiting writers on one lock; whole-run erasure tries removing it.
- Keep these metadata files with the recording root: retention never deletes them, a run's empty `.lock` included,
  since a `wardyn-rec` from an older image that shares the directory may be waiting on it.
- `wardyn-rec`'s `-out-dir` delivery uses the same fence for both original filenames.
- Its source stream is staged privately; the prepared local copy then overwrites in place under the run lock,
  retaining the destination's write authorization, ownership and permissions.
- New fallback files retain 0666 subject to umask.
- Ordinary `SaveCast` remains an atomic 0600 replacement.
- Filesystem storage requires local Unix advisory-lock and directory-sync support; a lock or sync error refuses the
  operation.
- Empty lock files are read-only across UIDs, and new marker directories retain the root's write permissions and
  inherited group semantics.
- Existing root and file permissions are not widened.
- This does not remove the fallback's masking or shared-volume trust limitations.
- Restoring a backup from before erasure restores that backup's recordings and fence state; erasure does not remove
  independent exports or sandbox-local capture files.

- Refusals, all before anything is erased:
  - the operator namespace (`erasure_operator_namespace`),
  - an unknown or empty `scopes` (`erasure_scope_unknown`),
  - a principal that does not resolve (`owner_unresolved`, `owner_ambiguous`),
  - and the person being the caller for any scope but `credentials` (`erasure_self_refused`; the admin token, which is
    no person, may erase anyone, and is audited as every other bypass is).

> [!WARNING]
> **What this does not reach.**

- Rows written before `WARDYN_AUDIT_SEAL=fields` was turned on, and before 0.8.6, are plaintext: no key covers them.
- A sealed field is stored as `seal2.<handle>.<ciphertext>`: the handle is a random id of the key (migration
  `0131_principal_key_handles` adds it to `principal_keys`), not derived from the person, and the erasure clears it
  from the key table,
  - so neither the row nor any copy of it (spool, SIEM sink, an export that carries the ciphertext, federation push) holds anything in the field that
    names the person, in any encoding,
  - and after the erasure nothing maps the handle back to them.
- A SIEM sink holds ciphertext for a sealed field, so after `audit_personal_fields` it holds nothing readable either.
- Its copies of the clear `actor`, `target` and `source_ip` columns are outside this scope, except the `actor` of rows
  written under `WARDYN_AUDIT_SEAL=full`, which is a subject id and reads `[erased]` after the erasure.
- Before turning `full` on, change any SIEM rule keyed on `actor`: from that moment it sees `subject:<uuid>` for a
  person, and the setting applies only to rows written after it is on.
- A backup restores the wrapped key and so the field until the backup expires or the wrapping key version is retired.
- A row waiting in an audit spool under the pending key when the person is erased is stored as `[erased]` when the
  spool drains.
- A pending row the drain cannot open (sealed under another pending key, or malformed) is moved to the quarantine
  sidecar `<spool>.quarantine` instead, as any line the store keeps refusing is.
- Erasure does not reach that file, which stays on the daemon's disk, mode `0600`, still sealed under the pending key
  it was written with, until you remove it.
- See [AUDIT-ACTIONS.md](AUDIT-ACTIONS.md#sealed-fields) for which fields are sealed and why the rest stay clear.

### Leavers and SCIM

- An identity provider can tell Wardyn that a person has left.
- Wardyn runs a SCIM 2.0 endpoint whose only job is to **remove access**:
  - it suspends a person (sessions cut, API tokens revoked, SSH keys deleted, every live run killed, runners
    refused, sign-in refused on every replica)
  - and, later or at once, purges them (stored credentials erased, workspaces handed to the operator, user grants
    deleted, runners revoked).
- SCIM never grants anything: a user or group created over SCIM is stored and gives no access, and roles still come
  from the sign-in token and the role map.
- It is off until `WARDYN_SCIM_TOKEN` is set, and it mounts only on a single-tenant, commercial-cloud Entra issuer.
- A SCIM request naming a user by id answers not found for a user of another issuer or tenant; group requests ignore such a user named as a member.
- A group `DELETE` is the one exception: before the group goes, it cuts the browser sessions and revokes the group-holding API tokens of every member it removes, a user of another issuer or tenant included. Until every cut is recorded the group stays, and the answer is a 5xx the identity provider retries. After the group is deleted, the sweeper also finishes the owed removal audit row of such a member; it cuts no session and revokes no token.
- A group read (`GET /scim/v2/Groups/{id}`, a filtered list, and the answer to a group change) lists only the members of its own issuer and tenant. The group itself is still found, listed and renamed by any issuer's endpoint, and on a deployment whose SCIM issuer or tenant changed, or that shares its database, a group `DELETE` removes the other issuer's members too.
- `GET /scim/status` lists only the people of its own SCIM issuer and tenant, and never a person an issuer portal introduced: that person's stuck steps are on [the portal's own status view](operations/api-tokens.md#suspend-reactivate-and-purge-a-portals-person). The same scope holds for a group removal: when the sweeper retries the owed audit row of a member of another issuer or tenant, after the group is gone, a failure it records is not listed here.
- A group lookup by `displayName` compares the whole name, spaces included, ignoring case. One that matches more than 100 groups answers 400 `tooMany` rather than a list that claims to be complete; narrow it by `externalId`.
- A group `PATCH` whose earlier member operation failed answers that failure first, as a 5xx the identity provider retries. A member add that reaches a group being deleted answers 404 only when nothing earlier failed.

| Provisioning event | What Wardyn does |
|---|---|
| `PATCH` with `active` false (or `POST` with `active` false) | **Suspend.** The answer is 5xx until every step is confirmed, so the identity provider retries; a restart or a failed teardown resumes the pending steps, including a run already `KILLED` whose teardown failed |
| `PATCH` with `active` true | **Reactivate.** Clears the deactivation and the purge schedule and nothing else: no token, key, run or old session comes back, and the person signs in again. Their runners connect again |
| `DELETE /Users/{id}` | **Purge now**, 204 once every step is done. Suspends first if the person is not already suspended |
| A suspended person past `WARDYN_SCIM_PURGE_AFTER` | **Purge**, by the sweeper on the elected sweeper leader; it also finishes any suspension or purge whose identity provider stopped retrying |

#### Turn it on

1. Put a bearer of at least 32 bytes (`openssl rand -hex 32`) in a Secret under `scim-token`.
2. On the chart, set `scim.enabled=true` and `scim.tokenSecretRef=<that Secret's name>`; elsewhere set
   `WARDYN_SCIM_TOKEN` (or `WARDYN_SCIM_TOKEN_FILE`). Wardynd refuses to boot without OIDC on a
   single-tenant issuer of the form `https://login.microsoftonline.com/<tenant id>/v2.0`, without TLS (its own,
   or `WARDYN_TLS_TERMINATED` behind your proxy), or with a token that is short, equal to its rotation twin or
   equal to the admin token.
3. In the identity provider's provisioning job, set the tenant URL to `https://<your host><base path>/scim/v2`
   and the secret token to the bearer.
4. Map Entra's `objectId` to SCIM `externalId`.
   - Wardyn matches a leaver by that object id first, then by the `entra:<tenant id>:<object id>` person, and uses an
     email only to widen a removal; without `externalId` a suspension can miss the person.
   - If any of its names is another principal (a person created under that address, say), nothing links, and when
     its emails name two different people, the suspension refuses until an admin resolves it.
   - `userName` and `emails` may change (renames are accepted as a projection update and the old values are kept as
     removal aliases); `externalId` may not change on a bound identity.
   - The email a user answers with is the one the last create, update or replace named as primary (else its first
     email), or for a PATCH the last address it sets, until the person's next sign-in records the email that sign-in
     carries.
5. If you provision groups, map each group's `externalId` to the value the sign-in's groups claim carries for it: the
   group's object id.
   - A SCIM group removal revokes a person's API tokens only when the token's login-time group snapshot holds that
     `externalId` (compared in lower case).
   - It also takes that `externalId` (compared in lower case) out of the groups Wardyn recorded at the last sign-in of the person the SCIM user is bound to. A group whose `externalId` is blank takes every group out and marks the record partial. It does the same for their last token exchange through each portal. A running run whose owner held a component only through that group is then refused credentials at its next mint or redeem. Only the person's next sign-in, or their next exchange through that portal, adds a group back.
   - If the app emits group names instead of object ids, a token whose login-time group snapshot is complete does not
     match: the removal cuts the person's browser sessions, and that token keeps the removed group's grants until the
     next sign-in or `WARDYN_ROLE_STAMP_TTL`. A token whose snapshot was truncated or never recorded is still revoked,
     and a group whose `externalId` is blank matches every token of the person. `scim.group.member_remove`'s
     `tokens_revoked` says how many were.
6. Check a test user: suspend them from the provisioning job, then confirm a `scim.user.deactivate` row and a
   `person.deprovision` row in the audit log ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).

#### What a purge removes

| Step | What it does |
|---|---|
| Suspend | Completed first, if it is not already |
| Erase | Credentials, masking copies, components, run setups and runner pools: see [Erase](#erase) |
| Workspaces | With `WARDYN_SCIM_LEAVER_WORKSPACES` set to `reassign` (the default), each workspace the person owns goes to the operator, renamed when the operator already has one of that name, and audited as `workspace.reassign`; `keep` leaves them. A step that cannot finish keeps the purge pending, and the sweeper retries it |
| Grants | User-subject grants and governance assignments: see [Grants](#grants) |
| Runners | Revoked with their unused registration tokens (`DELETE /runners/...`). Their name is cleared as the revoker or trust setter of any runner, and as the minter of a token made for someone else and of its runner. It stays on runner labels and drains they set, and an organization runner's token keeps their email for the claim's second-person check |
| Invitations, service identities | Invitations to the person deleted, their name cleared from the rest. A service identity they still sponsor keeps the purge pending until handed over (`PATCH /service-identities/{name}`) or retired |
| Drives | Listed by name in `person.deprovision`, never reclaimed, and the drives the person created are listed too. Reclaim storage with the steps in "Reclaiming a departed person's storage", and delete the drives they created as in "Member drives" |

- Migration `0186_purge_attribution_backfill` reopens the Runners and service-identities steps of purges that finished before it, so the sweeper runs the attribution clears for people purged earlier, once. The purge's `person.deprovision` row is not written again.
- The identity row stays as a tombstone with `purged_at` set.
- `PATCH active=true` on it is a 400 `invalidValue` (a denied `scim.user.write` row with reason `purged`), and the
  sign-in gate refuses it.
- A re-hired person needs a new identity, which means a new object id.

##### Erase

- The person's stored credentials, the masking copies of them, the components they saved, their run templates and
  their own Self-Hosted runner pools, through the same erasure entry point as
  `POST /people/{principal}/erasure`, with the `credentials`, `mask_copies`, `components`, `run_setups` and
  `runner_pools` scopes.
- Audit fields, run tasks, run outputs and recordings are not part of a purge: records retention usually outlives the
  leaver window, so erasing them stays a deliberate `POST /people/{principal}/erasure`

##### Grants

- The person's user-subject capability grants and governance assignments are deleted by a direct store call, audited
  in `person.deprovision`, never through the governance apply path.
- This deletes deny rows, which the governed path would treat as widening.
- It is safe for the rows keyed by the person's own principals (the sign-in subject and the object-id form) because
  the identity is a permanent tombstone whose subject can never authenticate again.
- A row keyed by an email alias is deleted only while no other principal holds that address (another active identity,
  or a live API token or person row under a different principal:
  - a revoked or expired token, a deactivated person row, and a principal whose identity is deactivated or purged hold
    nothing);
  - otherwise it stays, because a recycled address's new holder owns it, and `person.deprovision` counts it as
    `email_rows_kept`.

#### Rotating the token

1. Set `WARDYN_SCIM_TOKEN_NEXT` (the chart's `scim-token-next` key) to a new value and restart.
2. Point the identity provider at the new value.
3. Move the new value to `WARDYN_SCIM_TOKEN`, unset `WARDYN_SCIM_TOKEN_NEXT`, restart.

Either value is accepted in between, and each audit row names which slot matched, never the bearer.

#### An urgent leaver

Removal is as fast as the identity provider's provisioning cycle, which can be many minutes. For someone who must
lose access now, do not wait for it:

| Need | Use |
|---|---|
| End their console sessions and revoke their API tokens | `POST /api/v1/sessions/revoke` or `wardyn session revoke` with their subject or email. Both are wired by default whenever OIDC is |
| A person with no sign-in since the upgrade and no API token | The session cutoff is all that reaches them; their runs need `POST /api/v1/runs/{id}/kill` until they sign in once, which gives them an identity row the suspension can find |
| Their stored credentials | `POST /api/v1/people/{principal}/erasure` with the `credentials` scope |

#### What this does not cover

- **A stolen SCIM token is a deprovisioning weapon.**
  - It can suspend everyone, and a `DELETE` erases credentials at once; the purge delay does not apply to `DELETE`.
  - HTTPS only, per-replica rate limiting, an audit row per SCIM user write and per group member removal, and rotation without downtime are the mitigations. A group create, a rename and a member add write no audit row ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).
  - Rate limits are per replica, so an HA install's effective limit is the per-replica limit times the replica count.
- **Email recycling.**
  - For a person a sign-in has bound, an email alias widens the session cutoff only while no other principal holds
    that address, the rule a purge uses for [Grants](#grants).
  - While another principal holds it, a suspension and a SCIM group removal write no cutoff or session cut under the
    address.
  - The person's own credentials are reached through their subject and object-id forms and the identity deactivation,
    and the other principal's sessions, API tokens and SSH keys keep working.
  - Under an email, a suspension revokes API tokens and deletes SSH keys, and a group removal revokes API tokens,
    - only where the owning principal is one of the leaver's own forms,
    - never another principal's that merely carries the same address.
  - Deactivation never follows an email.
  - Each alias is resolved the way an erasure resolves a name, so a recorded principal wins over any email claim.
    - For a bound person, an alias that names only other principals (a person created under that address, say) is
      never one of their forms: nothing is cut, swept, killed or deleted under it.
    - A person no sign-in has bound is known only by their emails, so for them every alias is cut and the one principal
      each alias names is swept as theirs. A cutoff under such an alias also ends a session or token whose email claim
      spells it.
    - For a person no sign-in has bound, an alias that names more than one principal, or aliases that together name
      different principals, stops a purge before it touches anything. A bound person's aliases never fail for that.
      A directory that cannot be read stops either kind of person the same way. The request answers 5xx and a
      `person.deprovision` row says why.
    - A suspension in that state still deactivates the person's own identity row and cuts the sessions of the
      principal that row binds, never an email and never an object-id form another issuer's sign-in holds. Its
      other steps wait: it answers 5xx, a `person.deprovision` row says why, it stays pending with the reason on
      the SCIM status card, and a retry once the emails name one principal runs it in full.
    - A SCIM group removal stops the same way before it cuts a session or revokes a token. It stays pending with the
      reason, listed on the SCIM status card, and a retry finishes it once the person's emails name one principal.
- **Role changes that are not SCIM group removals** at the identity provider still lag until the person signs in
  again. A group removal also lags for API tokens when the sign-in's groups claim carries names, not the object ids
  the group's `externalId` holds ("Turn it on", step 5): it then cuts sessions only.
- **Identity-provider logout is opt-in.** Signing out at the identity provider does not end a Wardyn session unless `WARDYN_OIDC_BACKCHANNEL_LOGOUT` is on and the provider posts its logout token to `/auth/backchannel-logout` ([ENV.md](ENV.md#wardyn_oidc_backchannel_logout)), or `WARDYN_OIDC_FRONTCHANNEL_LOGOUT` is on and the provider's sign-out page loads `/auth/frontchannel-logout` with `iss` and `sid` ([ENV.md](ENV.md#wardyn_oidc_frontchannel_logout)), which is what Entra ID offers. SCIM deprovisioning is a separate revocation. A person's own sign-out ends their browser and CLI sign-ins and leaves their personal API tokens and SSH keys (`session.revoke` with `sessions_only`, [AUDIT-ACTIONS](AUDIT-ACTIONS.md)).
- **Shared computers.** After an SSO sign-out the console tells the person to sign out of the identity provider too. That session stays live, so the next person could press Sign in with SSO and arrive as them.
- **Long-lived connections.** A suspension kills every live run, which ends its attach and SSH sessions. Other
  console streams end at their next authentication check or reconnect.
- **A database writer** can clear `deactivated_at`, as it could any other row. The authority epoch only rises, so
  clearing it does not revive a credential minted before the suspension.
- **Other identity providers.** Non-Entra, multi-tenant and sovereign-cloud Entra issuers get no SCIM routes
  (boot refuses a SCIM token on them), but every sign-in on any issuer still passes the deactivation gate.
- **Audit rows written before 0.8.6** stay plaintext and are not reached by a purge; only retention or the
  legacy split removes them ([Erasing a person](#erasing-a-person)).

## Monitoring

Moved to [monitoring.md](operations/monitoring.md#monitoring).

## Approval notifications

A pending approval waits in the console until someone opens the Approvals page. With
`WARDYN_APPROVAL_NOTIFY` set, wardynd also tells a channel you name that one is waiting. Unset or empty
(the default) means no notification row is written and no worker runs.

- **What it guarantees.**
  - Every approval raised while the setting is on gets a durable outbox row in the same database transaction that
    creates the approval, at both places an approval can be created (the API raise paths and the broker's credential
    path).
  - A crash cannot leave an approval with no notification, and a raise that loses a dedup race writes nothing.
  - A worker on every replica then delivers each row at least once, or records a failure.
  - Approvals already pending when you turn it on get no notification.
- **Configuration.**
  - One JSON value, read once at boot; a change needs a restart.
  - The value holds URLs and secrets, so deliver it through `WARDYN_APPROVAL_NOTIFY_FILE` from a secret store where
    you can (see [ENV.md](ENV.md)).
  - Wardynd never logs it, and a boot refusal names a channel `id` and the rule it broke, never a URL, secret or
    token.

```json
{
  "console_url": "https://wardyn.example.com",
  "channels": [
    {"id": "sec-hook", "type": "webhook", "url": "https://hooks.example.com/wardyn",
     "hmac_secret": "<shared secret>", "bearer_token": "<optional>"},
    {"id": "sec-teams", "type": "teams", "url": "<Teams Workflows trigger URL>"},
    {"id": "locked-teams", "type": "teams", "url": "<authenticated Teams Workflows trigger URL>",
     "entra": {"tenant_id": "<tenant id>", "client_id": "<application id>", "client_secret": "<client secret>"}},
    {"id": "sec-slack", "type": "slack", "url": "<Slack incoming-webhook URL>", "redact_requester": true},
    {"id": "mail", "type": "smtp", "host": "smtp.example.com", "port": 587, "from": "wardyn@example.com",
     "to": ["secops@example.com"], "username": "<optional>", "password": "<optional>"}
  ]
}
```

- `id` is `[a-z0-9_-]{1,32}`, unique. It is the metric label and what the outbox stores; rotating a URL
  under the same `id` keeps pending rows deliverable.
- `type` must be one this build implements: `webhook`, `teams`, `slack` or `smtp`. Any other value refuses boot.
- `redact_requester` (optional, per channel, default false) leaves the run owner's principal and email out of that channel's messages, whatever its type.
- HTTPS is required when `hmac_secret` or `bearer_token` is set or the URL carries userinfo or a query.
  - Plain HTTP with none of those is allowed for a `webhook`, with a warning at every start: anyone on the path can read who asked and who was notified, and can forge a notice. Move such a channel to `https://`.
  - A `teams` or `slack` URL is itself the credential (a Teams workflow signature in the query, a Slack hook path), so
    it must always be `https://`; boot refuses anything else and the error never shows the URL.
- `console_url` is optional and must be `https://` with no userinfo, query or fragment.

**The webhook body, `wardyn.approval.v1`.** A `POST` of JSON with `X-Wardyn-Delivery: <delivery_id>`
and, with `hmac_secret` set, `X-Wardyn-Signature`. Only these fields are ever sent:

| Field | Meaning |
|---|---|
| `schema` | the literal `wardyn.approval.v1` |
| `delivery_id` | the outbox row's id, stable across retries |
| `event`, `tier` | `raised` at tier 0, `escalated` above it, or `test` for a test send, which carries only `schema`, `delivery_id` and `event` |
| `approval.id`, `approval.kind`, `approval.requested_at` | the approval |
| `approval.sla_due_at` | when the next tier is due; omitted when no later tier is scheduled |
| `run.id` | the run that raised it |
| `unit.id`, `unit.name` | the run's governance unit, when it has one |
| `requester.principal`, `requester.email` | the run's owner; omitted on a channel with `redact_requester` |
| `recipients[]` | `{role, email}` for each `notify` target of the tier that resolved to an address |
| `console_url` | `<console_url>/approvals`, when configured |

- The request scope (host, tool arguments, push paths), the reason text, the run title and any credential are never
  sent.
- The sandbox agent writes or influences them, and an approval is decided in the console, signed in, not from the
  message.
- Every string field is control-stripped, capped at 256 bytes and passed through the run's secret masker before
  encoding.

- **Teams and Slack messages.**
  - A `teams` channel posts a Teams Workflows message carrying one Adaptive Card; a `slack` channel posts a Block Kit
    incoming-webhook body.
  - Both are built from the same allowlisted fields as the webhook body and nothing else, so the request scope, the
    reason and any credential are absent here too.
  - The title is fixed text, `Approval waiting: <kind>` at tier 0 and
    `Approval still waiting (escalation <n>): <kind>` above it, where the kind reads Credential, Network access, Tool
    call, Sign-in needed or Push review.
  - Under it come the run's short id, the profile name, the requester (unless `redact_requester`) and the request time
    in UTC.
  - The only link is a button to `<console_url>/approvals`, from config.
  - Requester and profile text is control-stripped, capped at 256 bytes and masked, then made inert: Slack carries it
    in `plain_text` objects only, and the Adaptive Card escapes `&`, `<`, `>` and every Markdown character.
  - Any 2xx answer is success and the reply body is never read (a Teams workflow may answer 202 with none).
  - `hmac_secret` and `bearer_token` are webhook options; these two types are not signed.
  - A `teams` channel can instead authenticate with an Entra app, below.
- **Teams where anonymous workflows are blocked.**
  - Some tenants allow only workflows whose "Who can trigger the flow" is "Specific users in my tenant".
  - A `teams` channel with an `entra` object then sends an Entra app-only access token, from the client-credentials grant, with each message.
  - Set it up in this order:
    1. Register a single-tenant Entra app and add a client secret.
    2. Take its *service principal* object ID: Enterprise applications, then Object ID.
       This is not the object ID shown under App registrations.
    3. Create the workflow from the "Send webhook alerts from specific people to a channel" template.
       Alternatively, set the trigger's "Who can trigger the flow" to "Specific users in my tenant".
       Either way, add that object ID.
       Microsoft names service principals only under "Specific users", so use that mode.
    4. Copy the trigger URL.
    5. Add the channel with `url` and `entra` (`tenant_id`, `client_id`, `client_secret`).
    6. Deliver the value through `WARDYN_APPROVAL_NOTIFY_FILE` and restart.
    7. Check it with Send test, or with the next approval.
       Read `http_status:401` as "refused: check the object ID and the audience".
       Read `token_error:invalid_client` as "the client secret is wrong or expired".
       Confirm that the card actually appears in the channel: an accepted request is not proof that it was posted.
    8. A secret rotation needs a restart, like every other value here.
  - `tenant_id` and `client_id` are UUIDs; `client_secret` is not empty.
  - `authority` is optional: `https://login.microsoftonline.com` by default, and wardynd posts to `<authority>/<tenant_id>/oauth2/v2.0/token`.
  - `audience` is optional: `https://service.flow.microsoft.com/` by default, with its trailing slash, and the requested scope is `<audience>/.default`.
  - For a government cloud, set `authority` and `audience` from Microsoft's tables: [national cloud authentication endpoints](https://learn.microsoft.com/en-us/entra/identity-platform/authentication-national-cloud) and the Power Automate service audience table in [Add OAuth authentication for HTTP request triggers](https://learn.microsoft.com/en-us/power-automate/oauth-authentication).
    - GCC keeps the default `authority` and sets `audience` to `https://gov.service.flow.microsoft.us/`.
    - GCC High sets `authority` to `https://login.microsoftonline.us` and `audience` to `https://high.service.flow.microsoft.us/`.
    - DoD sets `authority` to `https://login.microsoftonline.us` and `audience` to `https://service.flow.appsplatform.us/`.
    - The audience is matched exactly, trailing slash included.
    - The Teams connector for Power Automate is not available in 21Vianet (China), even though Entra has an authority there. There is no Teams workflow to send to there, so do not use `entra` there.
    - In GCC, GCC High and DoD the workflow's post action must post as User, not Flow bot, per [the Teams connector reference](https://learn.microsoft.com/en-us/connectors/teams/). A webhook that answers 2xx can still fail downstream.
  - `entra` is refused on any other type and together with `bearer_token`; the error names the channel and the field, never a value.
  - Wardynd keeps the token in memory only, until five minutes (or half its life, if shorter) before it expires, and makes one token request however many messages are waiting.
  - A failed token request is remembered for 30 seconds, so a wrong secret costs one request per half minute.
    - A send that is cancelled by its own caller is not remembered. A send that runs out of time waiting on the token endpoint is, as `token_timeout`.
  - A 401 from the trigger drops the token held by that replica only; nothing is stored.
    - The retry may be claimed by another replica, which then uses its own cached token until it expires or the trigger refuses it too.
    - A refused token therefore costs at most the existing five attempts, however many replicas share the queue.
  - The secret and the token are never logged, stored, put in a class or an audit row, or sent to a run.
  - Whether a tenant's data policy allows this trigger at all, and what its authenticated URL looks like, is for you to check in step 7.
- **SMTP mail.**
  - An `smtp` channel takes `host`, `port`, `from`, an optional static `to` (a list of addresses) and optional
    `username` and `password`, which are set together; it takes no `url`.
  - An optional `helo` sets the name `EHLO` announces (default `localhost`), for a relay that rejects a non-FQDN one.
  - It sends a plain-text message, `Subject: [Wardyn] ` plus the same title as above, with the same allowlisted lines
    as the chat bodies and nothing else.
  - It sends over **verified STARTTLS only**:
    - wardynd refuses a relay that does not advertise STARTTLS (`starttls_missing`),
    - verifies the certificate against the system roots plus `WARDYN_TRUSTED_CA_FILE` with the server name set to
      `host` (`tls_verify`),
    - and authenticates only after that, with the mechanism the relay advertises in its AUTH list: `PLAIN` when
      offered, else `LOGIN` (what Exchange Online offers);
    - a relay offering neither (for example XOAUTH2 only) is dead as `auth_unsupported`, and nothing is sent.
  - There is no plaintext fallback and no option to skip verification, and implicit TLS (port 465) is not supported:
    use the submission port, usually 587.
  - Recipients are the static `to` plus each `notify` target of the tier (see below);
    - every address is re-checked at send time and one that is not a single bare mailbox (a display name, a list, a
      CR, LF, comma, semicolon, angle bracket or space, or over 254 bytes)
    - is skipped and never written to a header or the envelope.
  - With no recipient left the row is dead as `no_recipient` and the relay is not contacted.
  - The `password` has the same custody as a SIEM bearer token: keep the value in `WARDYN_APPROVAL_NOTIFY_FILE`.
  - Boot refuses a CR or LF in any smtp field and an address that is not a bare mailbox.
  - Boot refuses an smtp channel with no `to` unless a route tier that lists it names a notify target: without one every row for it would end dead as `no_recipient`.

**The service token notice, `wardyn.service_token.v1`.** A channel that sets `service_token_expiring` (optional,
default false) is also told when a service identity's API token is about to expire, on the same pass that writes its
`service_identity.token.expiring` audit row (`WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS`).

- The sweep writes one outbox row per opted-in channel on the transaction that marks the token warned, so each token's
  sponsor is told once per channel. A token warned before a channel opted in is not told again.
- A worker on every replica delivers it with the channel's sender, retries and signature. A row for a token revoked
  or deleted since is cancelled unsent; one whose token has expired is dead as `expired`. A row is also cancelled
  unsent, as `not_warnable`, when the identity was suspended or retired, the sponsor changed or lost access, or a
  revocation cut off the token since the sweep, and as `channel_opted_out` when its channel no longer sets
  `service_token_expiring` or is no longer configured.
- A dead row writes `service_identity.token_notice.fail`. A sent one is not audited.
- A `webhook` channel gets this body, signed like the approval body:

| Field | Meaning |
|---|---|
| `schema` | the literal `wardyn.service_token.v1` |
| `delivery_id` | the outbox row's id, stable across retries |
| `event` | `service_token.expiring` |
| `service_identity` | the identity's name |
| `token_id_prefix` | the first eight characters of the token id; never the token |
| `expires_at` | when the token expires |
| `days_left` | whole days left at send time |
| `sponsor` | the identity's sponsor |

- A `teams` or `slack` channel gets a card titled `Service identity token expires soon` with the same facts and no
  console link.
- An `smtp` channel writes to the sponsor's email from the people list, never to its static `to`. A sponsor with no
  valid email is skipped: the row ends `cancelled` with `no_recipient` and is not retried.
- `redact_requester` does not apply to this notice: the sponsor is the recipient, so the sponsor is named whatever the
  channel sets. An `smtp` channel's `to` is ignored for it, but boot validation still requires `to` (or a route tier that names a notify target).

: t=<unix seconds>,v1=<hex>`, where `v1` is the
HMAC-SHA256 of `<t>.<body>` (the timestamp, a dot, the exact bytes received) keyed with `hmac_secret`.
Reject a `t` more than five minutes old. Test vector: key `whsec_test_vector`, `t` 1700000000, body
`{"schema":"wardyn.approval.v1","delivery_id":"d"}` gives
`v1=b851b43234ba1d1386179e9f8785cf6c37337c6dee0791f8479579e0eb1e097a`.

**Routes, escalation tiers and recipients.** With `routes` absent, every approval goes to every channel
at tier 0. With `routes` set, the first route that matches an approval chooses its channels and tiers:

```json
"routes": [
  {"kinds": ["push_content"],
   "tiers": [{"after": "0s",  "channels": ["sec-hook"]},
             {"after": "30m", "channels": ["sec-hook", "mail"], "notify": ["profile_contact"]}]},
  {"units": ["<governance profile id>"],
   "tiers": [{"after": "0s", "channels": ["mail"], "notify": ["run_owner"]}]},
  {"tiers": [{"after": "0s", "channels": ["sec-hook"]}]}
]
```

- A route matches on `kinds` (`credential`, `egress_domain`, `tool_call`, `credential_reauth`,
  `push_content`) and `units` (governance unit **ids**, never names, so a rename cannot re-route).
  The unit is the run's leaf unit as bound at dispatch. An absent key matches anything; no match
  means no notification.
- A route has 1 to 5 tiers, and `after` (a duration such as `30m`) is zero or more and strictly ascending.
  - Every tier's rows are written when the approval is raised, due `after` past its request time, and a tier is sent
    only while the approval is still pending.
  - If it was decided first, the row is cancelled unsent.
  - A config change after a raise does not move scheduled rows, but `notify` is read from the current route's tier of
    the same number. If that tier is gone or dropped the channel, the row gets no `recipients[]` (`smtp` with no `to`:
    `no_recipient`). A removed channel's rows record `unknown_channel`.
  - Boot warns of an `after` at or beyond `WARDYN_APPROVAL_EXPIRY_AFTER`, unless expiry is off. Expiry is a sweep
    every `WARDYN_APPROVAL_EXPIRY_INTERVAL`, so such a tier sends only if due before that sweep.
- `notify` fills `recipients[]` (`{role, email}`) in the body: `run_owner` is the run owner's address,
  `profile_contact` is the leaf profile's contact email after the same re-validation the console applies.
  `unit_admins` is each person with a user-subject unit-admin grant on the run's unit or above. A group grant is never expanded, and no one outside that chain is read.
  A target with no address is skipped.
- A channel with `"redact_requester": true` omits `requester` from its body.
- Boot refuses a route that names an unknown channel or kind,
  - a profile that is not a uuid,
  - a tier list that is empty, longer than 5 or not strictly ascending,
  - a channel listed twice in one tier,
  - or `notify: run_owner` on a channel with `redact_requester` (the owner is the requester).

**At least once.** A crash between a successful send and recording it resends, so a receiver that cares
drops duplicates on `delivery_id`. A row that is retried keeps its `delivery_id`.

- **Retries and failure.**
  - Network errors, timeouts, HTTP 408, 429 and 5xx retry after 30 s, 1 m, 2 m, 4 m (±20%).
  - A row goes dead on its fifth failure,
    - on any other 4xx or a 3xx (redirects are never followed: a redirect would hand the body and signature to a host
      you did not name),
    - or when still unsent an hour after it came due.
  - A dead row writes one `approval.notify.failed` audit row and increments
    `wardyn_approval_notify_failed_total{channel}`.
  - Both carry an error class (`http_status:503`, `timeout`, `tls_verify`, `dial`, `redirect_refused`, `expired`, and
    for mail `smtp_reply:<code>`, `starttls_missing`, `auth_unsupported`, `no_recipient`), never a URL, a response
    body or a relay's reply text.
  - A `teams` channel with `entra` adds the token classes, which never touch the trigger:
    - `token_timeout`, `token_tls_verify` and `token_dial` (retried),
    - `token_error:<code>` for a recognised OAuth code such as `invalid_client`, and `token_http_status:<code>` for any other answer (retried only on 408, 429 and 5xx),
    - `token_redirect_refused` (not retried), and `token_malformed` for an answer with no usable token (retried).
  - A 401 from the trigger on an `entra` channel is retried as `http_status:401`, after that replica drops its token; a 403 is final.
    - Another replica may claim the retry and use its own cached token, so a new token on the next attempt is not guaranteed.
  - Terminal rows older than 30 days are deleted, 500 per tick.

**A per-run budget.** One run creates at most 25 tier-0 outbox rows per hour per route, or one raise's
where tier 0 names more channels, against chat floods. A raise over the budget still creates its
approval and shows in the console, but enqueues nothing; it increments
`wardyn_approval_notify_suppressed_total{channel}` and writes one `approval.notify.suppressed` audit row
per run per hour (per replica).

- **In the console.**
  - Every PENDING row on `GET /api/v1/approvals` carries `escalation_tier` and `sla_due_at` when its route has tiers:
    `escalation_tier` is the highest tier whose `after` has passed (the first notice is tier 0 and shows nothing),
    `sla_due_at` is when the next tier is due.
  - Both are read from the outbox at response time and never stored, so a decided approval carries neither, and a
    member sees them only on approvals of runs they own.
  - The Approvals cards show them as an "Escalated · level n" chip and an "Escalates in" countdown.
  - Settings has a read-only "Approval notifications" card (super admins) fed by
    `GET /api/v1/approval-notify/status` (security tier):
    - per channel its `id`, `type`, the destination **host** only (parsed from the URL, never a path, query or
      userinfo), `last_success_at`, the last error class and time, and `failed_last_hour` (rows dead in the last hour).
      No `last_success_at` means no delivery in 30 days.
  - `GET /api/v1/setup/status` adds a non-blocking `approval_notify` row, present only when the setting is on: `warn`
    when any row went dead in the last hour, on a removed channel too, otherwise `ok`.
  - The card's "Send test" button calls `POST /api/v1/approval-notify/channels/{id}/test` (security tier, the tier of
    the status read) and shows at once whether the endpoint took the message:
    - The path id is the only input. No body is read, so no URL, host, recipient or text can be supplied and a
      destination stays writable only through the boot config. An unknown id, or notifications off, answers `404`
      (`approval_notify_channel_not_found`).
    - Each channel takes two tests at once, then one every five minutes (`429`, `approval_notify_test_rate_limited`).
      The limit is per channel and per replica, so a deployment with several replicas allows each of them its own.
    - A `webhook` channel gets `{"schema":"wardyn.approval.v1","delivery_id":...,"event":"test"}`, signed like any
      delivery. A `teams` or `slack` channel gets a card titled "Test message: approval notifications" with the
      channel id, the time and a note that it requests no approval, and no link. An `smtp` channel gets the same text
      as mail with the subject `[Wardyn] Test message: approval notifications`, to its fixed `to` only; with none it
      answers `no_recipient` without dialling, even where approvals with dynamic recipients can be delivered.
    - The answer is `200 {channel, accepted, error?, at}` for every attempt. `accepted` means the HTTP endpoint
      answered `2xx` or the SMTP relay accepted the message; `error` is a class from the list above. A Teams workflow answers before it
      posts, so check the channel itself.
    - A test is one attempt and is never retried. It writes no outbox row, so it changes neither the last delivery
      nor the failure count above. The only record is an `approval.notify.test` audit row per attempt. It is written after the send and the
      answer waits at most five seconds for it. A row not confirmed by then may still be written or spooled afterwards;
      it is lost only if the store and the spool both fail, or if four earlier writes are still outstanding. In both
      cases wardynd logs a warning with the channel and the class, and the answer is unchanged.
- **Network policy.**
  - On Kubernetes wardynd's NetworkPolicy is default-deny for egress.
  - Add a rule for each notification endpoint, and for a corporate proxy if one fronts them, through
    `networkPolicy.egress.extra`, exactly as for SIEM sinks.
  - An `smtp` channel needs a rule for its relay's `host` and `port` too; it dials the relay directly, not through a
    proxy.
  - A `teams` channel with `entra` needs one for the Entra authority host too: `login.microsoftonline.com` by default
    (GCC too), `login.microsoftonline.us` for GCC High and DoD.
  - The delivery client uses the same transport as the rest of wardynd, so `WARDYN_TRUSTED_CA_FILE` applies to every
    channel (and the daemon proxy setting to the HTTP ones).

## Managed laptops: hybrid enrolment and audit federation

Moved to [hybrid-laptops.md](operations/hybrid-laptops.md#managed-laptops-client-mode-runners).

## Multi-user: who can change what

Moved to [who-gets-in.md](operations/who-gets-in.md#multi-user-who-can-change-what).

### Who decides who gets in: chart vs console vs IdP

Moved to [who-gets-in.md](operations/who-gets-in.md#who-decides-who-gets-in-chart-vs-console-vs-idp).

#### Wins a collision: chart / env

Moved to [who-gets-in.md](operations/who-gets-in.md#wins-a-collision-chart--env).

### Who writes the provider policy: console vs CLI/MDM

Moved to [provider-policy.md](operations/provider-policy.md#who-writes-the-provider-policy-console-vs-climdm).

#### Clearing a block

Moved to [provider-policy.md](operations/provider-policy.md#clearing-a-block).

### Four-eyes on governance writes: a walkthrough

Moved to [governance-writes.md](operations/governance-writes.md#four-eyes-on-governance-writes-a-walkthrough).

### Reclaiming a departed person's storage

Moved to [user-drives.md](operations/user-drives.md#reclaiming-a-departed-persons-storage).

#### 409 refusal

Moved to [user-drives.md](operations/user-drives.md#409-refusal).

### User drives on Docker

Moved to [user-drives.md](operations/user-drives.md#user-drives-on-docker).

#### The two lists name the same tree

Moved to [user-drives.md](operations/user-drives.md#the-two-lists-name-the-same-tree).

#### A member root CONTAINS a drive root

Moved to [user-drives.md](operations/user-drives.md#a-member-root-contains-a-drive-root).

### Capabilities: what one member, or one group, may do

Moved to [capabilities.md](operations/capabilities.md#capabilities-what-one-member-or-one-group-may-do).

#### `workspace_provider`

Moved to [capabilities.md](operations/capabilities.md#workspace_provider).

#### `model_provider`

Moved to [capabilities.md](operations/capabilities.md#model_provider).

#### `feature`

Moved to [capabilities.md](operations/capabilities.md#feature).

#### `GET /permissions/explain`

Moved to [capabilities.md](operations/capabilities.md#get-permissionsexplain).

### Custom components

Moved to [custom-components.md](operations/custom-components.md#custom-components).

### Per-user API tokens: stop sharing the admin token

Moved to [api-tokens.md](operations/api-tokens.md#per-user-api-tokens-stop-sharing-the-admin-token).

CLI sign-in: `WARDYN_CLI_SIGN_IN` is off by default and needs SSO. On, `wardyn login` signs a CLI in through the console with a device-bound session that renews a 1-hour token ([api-tokens.md](operations/api-tokens.md#cli-sign-in-wardyn-login)); while it is off, the CLI keeps using `WARDYN_TOKEN`.

### Tokens for a person who never signs in

Moved to [api-tokens.md](operations/api-tokens.md#tokens-for-a-person-who-never-signs-in).

### Delegated run management (portals)

Moved to [api-tokens.md](operations/api-tokens.md#delegated-run-management-portals). Portals with their own identity issuer, and the one-time step that switches them on, are in the same page ([issuer portals](operations/api-tokens.md#portals-with-their-own-identity-issuer)).

### Three roles, and who sets the walls

Moved to [three-roles.md](operations/three-roles.md#three-roles-and-who-sets-the-walls).

### When everyone is an admin, and what a refused person is told

Moved to [three-roles.md](operations/three-roles.md#when-everyone-is-an-admin-and-what-a-refused-person-is-told).

### UI apps with more than one user: use host mode

Moved to [three-roles.md](operations/three-roles.md#ui-apps-with-more-than-one-user-use-host-mode).

## The policy a run got

`GET /api/v1/runs/{id}/policy`, `wardyn run policy <run-id>` and the SDK's
`GetRunPolicy` answer "what was this run allowed to do?" after the run has
started, which the saved policy cannot: it is overwritten in place, and an
inline or default policy leaves no row at all. The answer comes from what
dispatch recorded in the append-only audit log, so it is what the sandbox's proxy
enforces, not a re-derivation:

- **The policy itself** is the `run.policy.resolve` envelope, as a normal policy
  document, with restart denies (`run.revive` `denied_added`) folded in.
- **Where it started** is the `policy_source` datum on the run's `run.create`
  row:
  - the saved policy (id, and its name and content as they read at launch), an inline policy, the default, or the governance profile the run's creator was bound to.
  - It is recorded already redacted, because the run's creator can read that row through `GET /audit`.
- **What changed at launch**: each difference's cause:
  `workspace`, `source_control`, `component`, `mirror`, `model_access`, `git_broker`,
  `overlay`, `unit`, `walls`, `wall_preset`, `org_disk`, `pool_disk`, `restart`, `limits` or `launch`.
  - The launch audit rows (`run.egress.add`, `run.requirement.*`, `run.artifact.redirect`, `run.bedrock.configure`, `run.egress.confine`, `run.ceiling.reassert`, `run.revive`) name the cause first; the rest are derived; anything nothing names is `launch`. `limits` is only ever claimed for a member the governance bound applied to.
- **Whether the saved policy has moved** (`stored_policy_now`) compares the
  saved policy today with its recorded launch content. A run from before the
  record existed can only say the policy was updated after launch, which a rename
  alone also does.

**Host marks.** `host_marks` marks each allowed host from the proxy config the runner was sent, after secret placeholders and placement, and `terminated` lists every host that proxy terminates once admitted. Hosts it opens on a port no entry names (under allow-all, all of them) are listed too, marked Inspected (`outside`): admitted, or held for first-use approval.

| Mark | Meaning |
|---|---|
| Inspected | Wardyn opens this traffic to add a credential or check it, so the sandbox must trust Wardyn's certificate. |
| Partly inspected | Wardyn opens only the destinations listed with it, so the sandbox must trust Wardyn's certificate for them. The rest of what this entry allows passes through unread. With no destinations listed: Wardyn opens some of the destinations this entry allows, and this record does not list which. The sandbox must trust Wardyn's certificate for those. The rest passes through unread. |
| Tunnel only | Wardyn passes this traffic through without reading it. It sees only the host name. Wardyn leaves the TLS connection intact, but a corporate upstream proxy that inspects traffic can still break an app that pins its certificate. |

**Who can read it.**

- Whoever can read the run (`GET /runs/{id}`): its creator or an admin.
- Anyone else gets the run's own `404` and a `not_owner` audit row.
- A portal's delegated token is refused `403` `delegation_scope`: the route is not on the delegation list.
- Below the super admin tier the policy's mount sources read `<redacted>`, and below the security admin tier grant secret names are dropped too (`redacted: true`), the same rule as reading a policy; `llm_inspection` secret values are never returned.
- Tier reach: a mount's host path is the super admin's to read and to set, on every policy, preset and governance profile read; a security admin keeps or removes a mount but never sees or changes its host path.
- The result is a policy document you can reuse as is only as a super admin; anyone else fills in the hidden values first.
- A run that used an organisation component's shared secret is the exception for everyone: its grant carries `shared: true`, which no authored policy may set, so the document is a record of the run and validation refuses it. Select the component again on the new run.

**What it does not cover:** hosts approved while the run was running (Approvals), credentials the run was handed (Credentials), folders added from a workspace or a drive, and Azure DevOps access that came from the connection's defaults.

- A run that has not reached sandbox setup answers `state: "not_yet"`, and one that ended before it `"never"`; the CLI prints the sentence and exits `1` so a redirect never writes an empty file.
- A run from before `policy_source` existed answers `complete: false`: its changes list only what the launch rows state.

**A draft before launch.** `POST /runs/policy-preview` makes the same authorization decisions as a launch and leaves credential liveness, autonomy and tool approvals and execution readiness pending. It uses its own `WARDYN_POLICY_PREVIEW_RATE_PER_MIN` bucket. Its dry-run denials share preflight's coalescing key and window, and no credential value is read or renewed. See [the SDK contract](sdk.md#policy-preview).

## Run lifetime: lease, extend, revive, ends

Moved to [run-lifetime.md](operations/run-lifetime.md#run-lifetime-lease-extend-revive-ends).

## Exercising member mode as an admin

Moved to [member-mode.md](operations/member-mode.md#exercising-member-mode-as-an-admin).

## Second user, same host

> [!NOTE]
> This recipe gives a second person their own SSO identity instead of the shared admin token.
> What that identity *can do* is exactly the **admin/member** model in [Multi-user: who can change what](operations/who-gets-in.md#multi-user-who-can-change-what) above.
> Under OIDC, `WARDYN_OIDC_OPERATOR_EMAILS` is the boot-required allowlist — an empty one **refuses to boot** unless `WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST=true`, which, absent a role map, instead makes every signed-in human admin (`validateOperatorPosture`, [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)).
> The admin token is always an admin and cannot be demoted ([ROADMAP.md](../ROADMAP.md)).

- A **remote** second person is a dead end regardless: both the bundled Dex and wardynd publish loopback-only (`127.0.0.1:PORT`, [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml)) by design.
- What *does* work is two people on the same box, each with their own identity, and takes setup `make setup` does not do for you:

> [!WARNING]
> **Read this before you hand someone a shell on this box.** "Loopback-only" bounds the network, not the *host*: every local user reaches `127.0.0.1`, and two of the published ports are not behind any Wardyn identity at all.
>
> - **Postgres, `127.0.0.1:${WARDYN_PG_PORT:-5432}`.** On a stack started from a checkout the password is `wardyn-dev`, a literal published in [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml). The one-line installer sets a random one, `WARDYN_PG_PASSWORD` in its `0600` `.env`.
>   - It is Wardyn's whole system of record.
>   - With the published password, `psql -h 127.0.0.1 -U wardyn wardyn` from the second person's own shell reads and REWRITES every run, every policy decision and the append-only audit log, under no Wardyn role and leaving no Wardyn audit entry.
>   - The admin/member split below is enforced by wardynd, so anything that goes around wardynd is not subject to it.
> - **The devcontainer-build registry, `127.0.0.1:${WARDYN_REGISTRY_PORT:-5010}`, with no authentication** — local users can read or remove a build's image, not replace it (pulled by digest).
>
> Both are governed by host access, so a second person you do not trust with the database is a second person you do not put on this box.
> Repoint them (`WARDYN_PG_PORT` / `WARDYN_REGISTRY_PORT`) and firewall the loopback ports if your host has more users than that — Wardyn does not do it for you.
> This is [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) residual #23 (the shipped default deployment collapses the audited insider into the trusted operator) seen from the operator's side.

1. **Turn local mode off.**
   - The containerized `make setup` path writes `WARDYN_LOCAL_MODE=true` into `deploy/compose/.env` (see the `WARDYN_ADMIN_TOKEN` row in [ENV.md](ENV.md)).
   - Left in place alongside a configured OIDC issuer, wardynd **refuses to boot** rather than silently winning over OIDC (`resolveLocalMode`, [`cmd/wardynd/boot_flags.go`](../cmd/wardynd/boot_flags.go)).
   - An explicit `-local-mode` with `-oidc-issuer` also set is refused unless `WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC=true` overrides it.
   - If you do override it, no login is ever required, for anyone, regardless of what you configure below.
   - A `make setup` re-run refuses outright on this combination (`refuse_local_mode_with_oidc`, [`scripts/up.sh`](../scripts/up.sh)), rather than proceeding into a boot that would then fail.

   In `deploy/compose/.env`:

   ```sh
   WARDYN_LOCAL_MODE=false
   ```

2. **Turn Dex on, and choose who's an admin.**
   - Dex is the `sso` compose profile.
   - Every other OIDC var already defaults to match the bundled [`deploy/compose/dex.yaml`](../deploy/compose/dex.yaml) client (defaults in the `wardynd` service's `environment` block in `docker-compose.yaml`), so the two you set are the issuer and the operator allowlist.
   - With OIDC configured an **empty** `WARDYN_OIDC_OPERATOR_EMAILS` refuses to boot, so list yourself: everyone listed is an **admin**, everyone else who can sign in is a **user** (`WARDYN_OIDC_ROLE_MAP` derives admin/user from SSO roles/groups instead).
   - A fresh `.env` from `make setup` already carries `WARDYN_OIDC_ROLE_MAP` (`demo@wardyn.local=admin,member@wardyn.local=user`).
   - A non-empty role map is a hard switch: a person it does not name is denied unless `WARDYN_OIDC_DEFAULT_ROLE` is set.

   ```sh
   echo 'WARDYN_OIDC_ISSUER=http://localhost:5556'        >> deploy/compose/.env
   echo 'WARDYN_OIDC_OPERATOR_EMAILS=demo@wardyn.local'   >> deploy/compose/.env   # one of the two Dex identities; your own email needs a staticPasswords entry in dex.yaml first
   docker compose -f deploy/compose/docker-compose.yaml --profile sso up -d dex wardynd
   ```

   - On the first boot with an issuer, wardynd exits nonzero if discovery fails. A deployment upgraded from 0.10.1 or older counts as a first boot, because the record of issuers began in 0.10.2.
   - A failed read of that record at boot, or one that takes more than 5 seconds, also counts as a first boot, so discovery failing then refuses boot.
   - Once wardynd has booted with that issuer, a provider that does not answer (no connection, a timeout, a TLS failure, a 429 or a 5xx) no longer stops boot. wardynd starts with sign-in closed (`/auth/login` answers 503), retries in the background, and `/healthz` shows `sso_pending: true`.
   - Any other discovery failure still refuses boot: a 4xx other than 429, a bad discovery document, or an extra scope the provider does not advertise.
   - While sign-in is closed, people already signed in keep their sessions, and API tokens and runs keep working.
   - Back-channel logouts are held, up to 256, and applied once the provider and its signing keys answer. Each one writes a `session.revoke.hold` audit row with a `token_sha256`; the applied `session.revoke` row carries the same value.
   - A held logout that fails verification, or one refused because the queue was full or the route was rate limited, is not applied. Setup status shows `sso_discovery`. The `sub` in the hold rows is not verified, and rate-limited rows carry no `sub`: check each person at the identity provider before revoking their sessions by hand.
   - Held logouts live in memory. Restarting wardynd while sign-in is closed loses them, and a crash leaves no record of the loss. To find them, look for `session.revoke.hold` rows in state `queued` whose `token_sha256` has no successful `session.revoke` row and no `unverifiable` or `refused_reserved` row. The `queued` row can be written just after its `session.revoke` row, so match on `token_sha256`, not on order.
   - An anonymous caller can fill the 256 places with well-formed tokens early in an outage. Genuine logouts that arrive after that are refused and recorded as `refused_queue_full`, not held: check those people too.
   - A mistyped `WARDYN_OIDC_INTERNAL_ISSUER` on an established deployment looks like an unanswering provider: check the logged `discovery_url`.
   - Compose's `depends_on: dex: condition: service_healthy` sequences the first boot only: after that, wardynd starts with sign-in closed if Dex is down, and retries.

3. **Give a third person their own login** (0.7.4 already ships `demo@wardyn.local` and `member@wardyn.local` below — this recipe adds a third identity).
   - For the bundled Dex, `staticPasswords` in [`deploy/compose/dex.yaml`](../deploy/compose/dex.yaml) is the authentication list — `enablePasswordDB: true` with no external connector means an email absent from it has no password to authenticate with, full stop.
   - (Dex authenticates, the operator list authorizes.)

   Mint a bcrypt hash (any bcrypt tool at the same cost works):

   ```sh
   htpasswd -bnBC 10 "" 'their-password' | tr -d ':\n'
   ```

   and add an entry alongside the two existing users:

   ```yaml
   staticPasswords:
     - email: "demo@wardyn.local"
       hash: "$2a$10$SDMtAYUgJDDzcanSySsoBuLPINvmRvxVpqg3WU9jfThQABkwBvaiK"
       username: "demo"
       userID: "demo-0001"
     - email: "member@wardyn.local"
       hash: "$2a$10$SDMtAYUgJDDzcanSySsoBuLPINvmRvxVpqg3WU9jfThQABkwBvaiK"
       username: "member"
       userID: "member-0001"
     - email: "person3@wardyn.local"   # not in the operator list ⇒ a user, once the role map or default role admits them;
       hash: "<paste the whole generated hash>"  # domain must clear WARDYN_OIDC_EMAIL_DOMAINS
       username: "person3"
       userID: "person3-0001"
   ```

   then reload it — `up -d` does not notice a bind-mounted file's *content*
   changing, only `restart` does:

   ```sh
   docker compose -f deploy/compose/docker-compose.yaml restart dex
   ```

   Then admit the new identity to Wardyn, or Dex authenticates it and Wardyn refuses the login with no role:
   - add `person3@wardyn.local=user` to the `WARDYN_OIDC_ROLE_MAP` already in `deploy/compose/.env`,
   - or set `WARDYN_OIDC_DEFAULT_ROLE=user`,
   - then `up -d wardynd` so it reads the new value.

4. **Each person signs in on their own.**
   - The browser is redirected to Dex directly for the login leg.
   - So both `:8080` (wardynd/UI) and `:5556` (Dex) must be reachable from each browser.
   - At a shared console nothing more is needed; otherwise use an `ssh -L 8080:localhost:8080 -L 5556:localhost:5556 <host>` tunnel per person otherwise (a tunnel to the existing loopback bind, not a change to Wardyn's network posture).
   - Each clicks **Sign in with SSO**.

> [!WARNING]
> `WARDYN_OIDC_EMAIL_DOMAINS` is a separate knob with a different failure mode: an **unset** value is not "deny all", it fails **open**.
> Any account the IdP authenticates gets a session, and without the domains list the `email_verified` claim is not checked at all unless `WARDYN_OIDC_REQUIRE_EMAIL_VERIFIED` is on (the domain check lives inside the domains branch — `AllowedEmailDomains`, [`internal/auth/oidc/oidc.go`](../internal/auth/oidc/oidc.go)).

- Compose already pins it to `wardyn.local` (`docker-compose.yaml`), so this stack is fail-closed as shipped; re-point it when you swap Dex for a corporate IdP.
- `WARDYN_OIDC_REQUIRE_EMAIL_VERIFIED=true` applies the `email_verified` check without a domains list (default off): a missing claim counts as unverified and is refused, exactly as below, so on an IdP that never sends it (Entra) it denies every login.
- With the domains list set, `email_verified` **absent** from the id_token and `email_verified: false` are two different denials, logged and coded separately (`auth_error=email_verified_absent` vs `email_unverified`).
  - Entra ID tokens typically omit the claim entirely rather than sending it false.
  - Every login against such a tenant with the domains list set is denied, by design, with no opt-in flag to relax it.
  - On such an IdP prefer `WARDYN_OIDC_ROLE_MAP` against the signed `roles`/`groups` claims (plus the app registration's "assignment required" setting) instead of the domains list.
- `WARDYN_OIDC_CLIENT_SECRET` is optional: PKCE S256 is sent on every login regardless.
  - So a **public client** registration (a SPA/native-app client type with no secret — some IdPs refuse to issue one for a confidential client) works the same as a confidential one.
  - Leave it unset for that shape; nothing else in the OIDC config changes.
  - **Exception (0.8.2):** an Azure DevOps row with `token_mode: minted_pat` needs a confidential app.
  - The row must name Wardyn's own sign-in app and this secret must be set, or saving the row is a 400 and the row is unusable (`ado_pat_needs_console_app`).
  - On a public-client registration, move the console redirect URI to the **Web** platform, add a client secret and set this variable; `AADSTS700025` means the redirect is still on a public-client platform.

## Launch presets

Moved to [launch-presets.md](operations/launch-presets.md#launch-presets).

## Run templates

A run template is a saved run setup that a person keeps for themselves, an organisation administrator publishes to
everyone, or a group's template managers publish to that group (`/api/v1/templates`, [sdk.md](sdk.md#run-templates)).
Migration `0165_run_templates` adds `run_templates`, the immutable `run_template_revisions`, `template_group_admins`
and `template_group_labels`.

- A template is content, never admission: it grants nothing.
  It holds references (secret names, workspace and drive ids), never values, and the people it is shared with see those
  names.
- Each audience holds at most 200 templates per person, 200 per group and 500 for the organisation, counted under a
  lock per audience. A name is unique within its audience, compared case-insensitively.
- Organisation templates are written by an administrator in the Admin view. In the User view an administrator is a
  member, so publishing to the organisation is a copy made from the Admin view.
- A group's template managers hold a grant an admin writes with `PUT /api/v1/admin/template-group-admins`
  (`{group_id, person, label}`); there is no console screen for it in this release. The grant is stored in canonical
  form and reaches nothing but that group's templates. A group write re-reads it inside its own transaction, so a
  revoke and a write never both succeed.
  - `label` is the group's display name beside its templates. It is display only: authority follows the group
    identifier the sign-in provider sends.
  - That identifier is what access follows. A group deleted and re-created under the same identifier (a name-based
    provider) reads and manages the old group's templates; delete those templates first, or use a provider whose group
    identifiers are never reused.
  - The person resolves as `?owner=` does on the secrets routes: a known name or email is stored as that principal,
    so the revoke and erasure that name the person find it. An email that matches no one, or more than one person,
    is refused (`422` `owner_unresolved` or `owner_ambiguous`); grant by subject, or after the person first signs in.
- A `kind: policy` template holds only run-wide network, credential and access-rule keys. Saving one never writes a
  stored policy.
- Erasure's `run_setups` scope removes a person's templates and grants ([Erasing a person](#erasing-a-person)); the
  SCIM purge asks for it.

## Harness images

New Run offers a harness only when a sandbox image on this server carries its CLI. A launch that includes any other
harness is refused `422` `harness_not_installed`.

| Harness | On a published install | What the operator does |
|---|---|---|
| Claude Code | Mapped to the agent base image, which does not include the Claude CLI, so New Run refuses it | Build the image (`make agent-images`, [`deploy/images/README.md`](../deploy/images/README.md)), register it under `claude-code` in [`WARDYN_AGENT_IMAGES`](ENV.md) and restart wardynd |
| Codex CLI | The published image carries the CLI | Nothing |
| Two or more harnesses in one run | No published image carries two CLIs: refused `harness_set_no_image` | Build a set image (`make agent-image-harnesses`) and declare it under a `+` key |

[The image a run's harnesses start from](operations/build-images.md#the-image-a-runs-harnesses-start-from) has the selection rule, the `+` set key, the build steps and the Kubernetes note.

## Console branding

Moved to [console-branding.md](operations/console-branding.md#console-branding).

## Workspaces: three tiers

A workspace is not one unit of configuration. Wardyn splits it into three:

1. **Source** (tier 1) — a repo or local directory configured ONCE, in a shared library: its own requirements contract, its own scan profile and status, deduplicated by canonical identity (locator + ref).
   - `GET/POST /api/v1/sources`, `GET/DELETE /api/v1/sources/{id}`, `POST /api/v1/sources/{id}/scan` (`mountLibraryRoutes`, [`internal/api/sources.go`](../internal/api/sources.go)) — there is no separate `/sources/{id}/requirements` route, and no `PUT` either.
   - A source's own contract is authored by re-`POST`ing an existing identity to `POST /api/v1/sources` with a new requirements body, which applies it; the write-once `handleUpdateSource` that `PUT` used to reach is gone, not stubbed.
2. **Base image** (tier 2) — a shared catalog row: registry, custom, or BYO.
   - "Recommended" is never a catalog kind — it is a per-workspace DERIVED build, excluded by a database CHECK constraint, not by convention.
   - None runs as-is: the image builder wraps each with runner tools ([ENVBUILD.md](ENVBUILD.md)); without one the run is refused `image_builder_unavailable`; Kubernetes refuses a wrapped image. `wardyn run --experience background --command '<command>' --workspace <id>` (no model) on a recommended image needs no builder.
   - `GET/POST /api/v1/base-images`, `DELETE /api/v1/base-images/{id}` — there is no `GET` by id (`handleGetBaseImage` went with its route).
3. **Workspace** (tier 3) — an ordered list of attachments (library sources, or inline ephemeral scratch dirs) plus an optional catalog image.
   - Attachment order is load-bearing: `attachments[0]` is the primary, the same rule a single `sources[0]` carried before the split.
   - The floor is one attachment — an ephemeral scratch dir, seeded structurally so the invalid empty state cannot be built.

- `wardyn source list|create|scan|rm` manages tier 1 from the CLI; `wardyn workspace create --attach SOURCE-ID[@target][:ro|:rw]` composes a workspace from already-configured sources. `--add` and `--attach` keep the order given; the first source is the primary one.
- Deleting a source or image that workspaces still use answers `409` naming every workspace attaching it (`handleDeleteSource` / `handleDeleteBaseImage`).
- `?force=1` detaches them instead — for an image that means "fall back to the derived recommended build", for a source it un-mounts code, which is why the refusal is the default. A forced source delete is refused when a workspace would be left with no source; give it another first.

### The effective contract is one pure fold

A workspace's effective requirements come from `FoldWorkspaceContract`
([`internal/types/workspace_contract.go`](../internal/types/workspace_contract.go)) over its attachments, the attached
sources' own contracts, and the workspace's own overlay rows — computed at the
store's hydrate pass, never stored duplicated. Precedence, in order:

- each attachment contributes its source's contract, in attachment order;
- a `write:<path>` row is DROPPED unless `<path>` is that source's own locator.
  - A shared source cannot declare write access to a path it doesn't own and silently widen a sibling mount in every workspace that attaches it;
- when two attachments contribute the same key the merge is fail-closed: the LEVEL takes the strongest contributor (required beats optional), the PROVENANCE the weakest (`scan_seeded` beats `operator_set`).
  - So a row that came from reading untrusted repo content never auto-grants a credential even when another contributor declared the same key as a direct operator act;
- the workspace's own overlay rows replace the merged value outright — an overlay cannot REMOVE a key (a per-attachment override does that, next).

With no attachments, or all-ephemeral ones, the fold is exactly the overlay —
which makes migration `0031` provably behavior-identical for every workspace that
predates it.

### Per-attachment overrides are modeled but not yet operator-reachable

- `WorkspaceAttachment.Overrides` lets a workspace disable (`off`) or re-lane (`optional`/`required`) a requirement key ONE of its attached sources declares — mount a repo read-only to read its code without inheriting its build secrets, say.
- The fold above honors it.

> [!IMPORTANT]
> **There is no write path to it yet**: no field on the workspace write endpoints, no CLI flag, no wizard control sets `Overrides`, and every attachment Wardyn builds today carries `SourceID`/`Target`/`Writable` only.
> Modeled and folded, not operator-reachable, until a write surface ships.

### The requirements contract: Required or Optional, nothing else

- Every control a source or workspace can carry — a secret by name, an egress host, write access to a directory, a named integration — is a row with ONE axis.
- **Required** rides along with every run that attaches the workspace, **Optional** is a per-run opt-in.
- `PUT /api/v1/workspaces/{id}/requirements` writes the workspace's own overlay rows (`handleSetWorkspaceRequirements`, [`internal/api/workspace_requirements.go`](../internal/api/workspace_requirements.go)); the workspace detail page is the surface that writes them.
  - A `write:<path>` key is checked against the server's own files, unless the path is a folder the workspace binds to a person's runner or a path inside one: such a key is checked by its text alone ([A workspace folder on your runner](operations/hybrid-laptops.md#a-workspace-folder-on-your-runner)).
- Launch and preflight both read `effectiveRequirements(ws)` — the same fold — so Review can never predict something launch won't do.
- A `scan_seeded` requirement can never auto-grant a secret on its own: the scanner reads untrusted repo content, so only an operator's direct declaration attaches a credential (the fail-closed provenance rule above).

## Integrations

Moved to [integrations.md](operations/integrations.md#integrations).

## Open sessions while the database is unreachable

- An open terminal, desktop, window on a Mac, app session, inbound stream, SSH connection or port forward checks every 30 seconds
  that its person may still use it. A check that answers no (signed out, revoked, an ended grant, a profile that now
  denies it) ends the session at once.
- A check that gets no answer, because the database is unreachable or slow, does not end it. The session asks
  again every 5 seconds and ends only when no check has answered for the session budget, counted from the first
  unanswered one. A terminal or port forward takes no input meanwhile.
- Set the budget with `"sessions": {"unconfirmed_budget_s": N}` in `PUT /site-config`. N is 0 to 120 seconds; the default is 30. With 0 a session ends at the first check that gets no answer;
  an owner's SSH connection, which before 0.10.4 never closed on one, now does too. Each wardynd reads the setting at most once a minute; a session keeps the budget it started
  with. A wardynd that has not yet had a read answer uses 0 until one does.
- So a database outage ends an open session about 30 seconds plus the budget after its last good check: about 60
  seconds by default, 155 at 120. A terminal closes in a way the console reconnects on; a desktop viewer
  retries. An inbound stream also keeps its own 30-second grace since its last good check.
- Every such wait writes a `session.unconfirmed` audit row, at a budget of 0 too: `rode_through` when a check
  answered again, `ended` when the budget ran out, `refused` when a check that answered no ended the session
  inside the wait, `closed` when the session ended by itself inside the wait.

## Network: upstream proxy and egress redirects

- `SiteConfig` (`GET`/`PUT /api/v1/site-config`, `wardyn site-config get|set`) is the operator-wide network config, kept in Postgres beside [State stores](#state-stores): the corporate upstream proxy and the outbound redirects every run's egress inherits. Unconfigured is a valid, common state.
- `PUT /site-config` replaces the keys the body names. A top-level block the body leaves out keeps its stored value: `agent_providers`, `model_providers`, `workspace_providers`, `components`, `images`, `sessions`, `features`, `desktop_watermark`, `macos_vm`, `branding`, `policy_help`, `internal_hosts`, `upstream_proxy_no_proxy`, `governance_max_depth`, `sign_in_help_text` and `sign_in_help_url`. Inside `macos_vm`, each switch and limit left out is kept too. `runners`, `recording`, the egress baseline, `integrations` and `onboarding_completed_at` change only through their own routes. To turn something off, send it: `"allow_kept_machines": false`, or `"images": {"admission": {"mode": "off"}}`.
- `features` holds one switch for each feature new in 0.11: `org_sites`, `windows_vm`, `run_move`, `machine_snapshots`, `local_window`, `preview_urls`, `component_request_rules`, `org_runner_drives`, `guest_kernel_sensor` and `run_tracing`. Each is off until an admin sends `"enabled": true`, and `"enabled": false` turns it off. Inside `features`, a key left out is kept. A key sent replaces that key's other settings, and keeps its stored switch when sent without `enabled`.
- A write that turns on, or sets a setting of, a key whose feature this release cannot turn on yet is refused with `400` `feature_unavailable`. Leaving the key out, `{"enabled": false}` and a document that sends back what is stored are always accepted. Such a key reads off whatever the database holds.
- A switch stored while its key was unavailable, by a downgrade or a database edit, takes effect with no new write when a release that can turn that feature on starts. On 0.11 or later, check `features` with a 0.11 or later `wardyn site-config get` before you upgrade.
- A release older than 0.11 keeps a stored `features` block but does not show it in `wardyn site-config get`. There, read the stored row: `psql "$WARDYN_PG_DSN" -Atc "SELECT config->'features' FROM site_config"`. Or upgrade first, then read `features` and turn off what you do not want.
- `GET /setup/status` reports each feature that is on under `features`, and leaves it out when off: `org_sites`, `windows_vms`, `run_move`, `machine_snapshots`, `local_window`, `preview_urls` with `preview_max_visibility`, `component_request_rules`, `org_runner_drives`, `guest_kernel_sensor` and `run_tracing`. `site_config.write` records `features_enabled` and `features_changed`.
- It lives in the database, so `make reset` and `make reset-all` take it with the volume. To keep it, run `wardyn site-config get > corp-baseline.json` before and `wardyn site-config set corp-baseline.json` after. The document carries secret **names**, never values, so it is safe to keep beside the repo.
- Values never round-trip, so `set` re-attaches the names even when a named secret was never restored. It prints a warning for each dangling ref, and the setup checklist's "Site config" row grades `warn` while one remains.

**Restoring the network settings at boot (`WARDYN_SITE_CONFIG_SEED_FILE`).**

- The upstream proxy (`upstream_proxy_url` or `upstream_proxy_secret_ref`), its bypass list (`upstream_proxy_no_proxy`) and `internal_hosts` live only in the site-config row, so an estate that rebuilds its database loses them.
- Keep them in a file in Git and point `WARDYN_SITE_CONFIG_SEED_FILE` at it (chart: `siteConfigSeed`):

```json
{
  "upstream_proxy_secret_ref": "corp-proxy",
  "upstream_proxy_no_proxy": [".corp.internal", "100.64.0.0/10"],
  "internal_hosts": [{"host_suffix": "git.corp.internal", "cidrs": ["10.0.0.0/8"]}]
}
```

- At every boot, before serving, `wardynd` writes each of those settings the stored site config does not have (no row, or the field empty), under the site-config lock, so two replicas booting together write once.
- Every other key of the document is kept as it was, and the write is audited as `site_config.seed`.
- A setting the database already has is **never overwritten**: if it differs from the file, one warning is logged and `/setup/status` shows a `site_config_seed` info row saying the database value is in effect.
- The upstream proxy is one setting: its URL and secret reference together.
- The consequence: to remove a seeded setting, remove it from the file; clearing it in the console lasts until the next restart.
- Any other key, malformed JSON, or a value `PUT /site-config` would refuse (an embedded `user:pass@` among them) refuses boot.
- That includes a host in a spelling the proxy refuses in every request, such as `010.0.0.1`, here or in the default policy file (`WARDYN_DEFAULT_POLICY`); the error names the file, the field and the entry.

> [!IMPORTANT]
> Use `upstream_proxy_secret_ref`, never a credentialed URL.

- The file restores the **reference, not the secret**.
- With the default Postgres secret store a wiped database loses the proxy credential too, so after a rebuild re-create that secret (or keep it in an external secret store).
- Until then the `site_config` row of `/setup/status` warns that a referenced secret is not set.
- A captured document carries `onboarding_completed_at` when the install it came from finished the Getting Started funnel, and `set` forwards it verbatim, so the same file works through `curl` and as the MDM-delivered `/etc/wardyn/site-config.json`.
- The server owns that mark. The write ignores the file's copy and carries the stored one forward, so a baseline restores corporate network config and never the funnel's completion state. `PUT` never refuses a body over this field ([`internal/api/site_config.go`](../internal/api/site_config.go), `handlePutSiteConfig`), because a refusal would only have broken the recovery flows.
- When the file's copy is dropped (a baseline applied after re-onboarding, or the MDM file re-applied to a laptop that has since finished its own funnel), the response says so (`onboarding_completed_at_ignored`) and `set` prints a warning.

> [!IMPORTANT]
> **A SiteConfig write reaches only runs dispatched after it lands.**

- The fields that shape a run's egress (`internal_hosts`, `upstream_proxy_no_proxy`, `trusted_ca_pem`, the egress redirects) are compiled into the sidecar's proxy config at dispatch and read once at sidecar startup. A running run keeps the config it started with, however often you fix the SiteConfig underneath it.
- A host in one of those fields, the upstream proxy URL, `scm_hosts` or a model provider's base URL is refused at write in a spelling the proxy refuses in every request. Such a spelling is an IP address in a non-standard form (`134744072`, `010.0.0.1`) or a host with a character outside ASCII. A stored one, or an upstream proxy URL in a secret, stops each run that carries it from starting.
- `PUT /site-config` says so in its response (`applies_from: "next_dispatch"`).
- The console repeats it in the toast on saving the upstream proxy (`saveUrl`, `saveAsSecret` and `saveSecretRef` in [`corp-network-proxy.tsx`](../ui/src/app/components/screens/setup/corp-network-proxy.tsx)) and the egress redirects (`setRedirects` in `corp-network-egress.tsx`). No other console write of site config does, and `PUT /site-config` or `wardyn site-config set` has the response field and nothing else.
- Live sidecar reload is out of scope: a running sandbox's egress posture must not change under it with no audit row to show why.
- A run already refused on a field you just corrected stays refused. Kill it and start a new one; a killed run cannot resume.

### Upstream proxy: plain URL vs. secret

| Field | Holds | When and why |
|---|---|---|
| `upstream_proxy_url` | a plain URL (`http://proxy.corp.internal:8080`), stored and read back in the clear | A proxy address is topology, not a credential, and a mistyped one has to be readable to debug. |
| `upstream_proxy_secret_ref` | the *name* of a secret holding the proxy URL | for a proxy that needs an embedded credential (`http://user:pass@proxy.corp.internal:8080`) |

> [!IMPORTANT]
> **An `upstream_proxy_url` carrying a `user:pass@` is rejected server-side, always** (`validateSiteConfig`, [`internal/api/site_config.go`](../internal/api/site_config.go) — `PUT /site-config` 400s).
> A guarantee, not a UI courtesy: even a client that skips its own check cannot persist a credential in the clear this way.

- Put a credentialed proxy URL in a secret instead:

```sh
wardyn secret set upstream-proxy-url          # paste the full, credentialed URL
# then reference it by name in the applied site config:
#   "upstream_proxy_secret_ref": "upstream-proxy-url"
```

- Both paths are checked by the **proxy sidecar's own loader** (`proxy.ValidUpstreamProxyURL` over `parseUpstreamProxy`), not by a second copy of the rule: an `http://` scheme, a host, and a port in 1-65535.
- The plain `upstream_proxy_url` is checked at the write — a port the sidecar refuses used to save with `200 OK` and then `os.Exit(1)` the egress sidecar of every dispatched run at container start.

A URL held in a secret is checked at
DISPATCH instead, because no write-time validator can see inside the secret.
It is refused there with an audited reason (`unloadable-upstream-url`, a
`run.upstream_proxy.resolve` failure) and the run does not start, rather than being delivered.
A URL refused only for its host's spelling, such as `http://010.0.0.1:3128`, is the exception: it is delivered with the reason `upstream-url-host-refused`.
The run's proxy refuses its config, naming the entry, and the run does not start rather than go around the proxy you named.

- If both fields are set, `upstream_proxy_url` wins — harmless mid-migration from one to the other, but don't rely on it; clear whichever you're not using.

> [!IMPORTANT]
> **`http://` only — an `https://` upstream proxy URL is rejected server-side, always** (`validateSiteConfig`, same file).

- The corporate proxy must allow `CONNECT` to every destination port the policy allows, port 80 included: a plain-HTTP request and a non-443 destination are also sent as `CONNECT host:80` or `CONNECT host:port`, which a stock Squid refuses.
  - In Squid, add the ports to `acl SSL_ports port ...` (for example `acl SSL_ports port 80`), or allow `CONNECT` for those ports in a separate `acl`.
- The hop from wardyn-proxy to your corporate proxy is a plaintext CONNECT + `Proxy-Authorization` header; an `https://` URL would need a TLS wrap the sidecar doesn't do, or would leak that Basic credential in cleartext.
- Dispatch applies the same gate (`resolveUpstreamProxyURL`, [`internal/api/runs_bedrock.go`](../internal/api/runs_bedrock.go)), and a secret referenced via `upstream_proxy_secret_ref` carries the same restriction — store the plain `http://` proxy URL in the secret even when it embeds a credential.
- When a configured upstream proxy cannot be resolved at dispatch or revive (a secret that cannot be read or does not exist, a reserved secret name, no secret store, or a value that is not a loadable `http://` URL), the run is not started and the revive is refused with `upstream_proxy_unresolved`. Clear `upstream_proxy_url` and `upstream_proxy_secret_ref` to run with direct egress.

### Upstream proxy: the bypass list (`upstream_proxy_no_proxy`)

- With an upstream configured, **every** forward dial is `CONNECT`ed through it, and the sidecar resolves the name for its own private/reserved-IP guard before it does.
- So on an estate whose endpoints are private (a VPC endpoint / PrivateLink, an in-cluster service, a corp mirror on RFC 6598) a name that resolves here is refused `builtin:private-ip` before the corp proxy is asked.
- `internal_hosts` lifts that guard.
- What happens next depends on the estate's routing, and there are two kinds:
  - **The sidecar can resolve and reach the endpoint itself** (a private resolver answers the name here, and the sidecar has a route to the range), while the corporate proxy has no route to it.
    - List the name in `upstream_proxy_no_proxy` so the sidecar dials it directly, and in `internal_hosts` to lift the guard: the estate needs both.
  - **The corporate proxy is the only route to the private range** (the sidecar cannot resolve or reach the endpoint).
    - Do not use the bypass: list the name in `internal_hosts` only and let the corporate proxy dial it.
    - The recipe is under "[Bedrock on a private endpoint](#bedrock-on-a-private-endpoint)" below.
- `upstream_proxy_no_proxy` is the bypass — the operator-hop equivalent of the `NO_PROXY` the sandbox already honours internally, spelled the same way.
- An entry is for a host the sidecar can itself resolve and reach directly:

```jsonc
"upstream_proxy_url": "http://proxy.corp.internal:8080",
"upstream_proxy_no_proxy": [
  "vpce.amazonaws.com",     // host or domain suffix (a leading "." is fine)
  "mirror.corp.internal",
  "100.64.0.0/10"           // CIDR, matched against a literal-IP destination
]
```

- Suffix entries match names; CIDR entries match only a destination written as an IP literal, never a hostname that resolves into the range — the same rule as Go's `NO_PROXY` (`bypassUpstream`, [`internal/egress/proxy/egress_target.go`](../internal/egress/proxy/egress_target.go)).
- So on an estate where AWS resolves into CGNAT, `100.64.0.0/10` bypasses nothing for `portal.sso.<region>.amazonaws.com`; list the name or its suffix.
- Wildcards are refused at write time: "bypass everything" is spelled by clearing `upstream_proxy_url`, not by one character in a list.
- An entry that is neither a CIDR nor a host is a 400 too, because the proxy drops what it cannot compile and a typo would otherwise mean "still proxied" — silently, at run time.

> [!IMPORTANT]
> **It changes which hop dials; the guard binds both columns.**

- A bypassed dial falls straight through to the same unconditional private/reserved-IP guard an unproxied dial faces, and a dial that goes THROUGH the corp proxy is vetted too.
- The sidecar resolves the name for the guard before it hands the hostname over.
- Either way the destination still needs its `allowed_domains` entry, and `internal_hosts` is the only field that lifts the guard — the bypass never does.
- The bypass is the other half of the same configuration: it decides which hop takes the dial.
- Where the corp proxy has no route to the endpoint and the sidecar does, the two fields are set together; where the corp proxy is the route, only `internal_hosts` is set:

| | Without `internal_hosts` | With `internal_hosts` |
|---|---|---|
| **No bypass** | the guard resolves the name and refuses `builtin:private-ip` before the corp proxy is asked (a name this proxy cannot resolve at all still goes to the corp proxy) | the guard lifts and the HOSTNAME is handed to the corp proxy; see [below](#no-bypass-with-internal_hosts) |
| **Bypassed** | dialled directly, then refused `builtin:private-ip` | **reaches the endpoint** dialled directly (`rule_source: site-config:internal-host`) |

- The left column is the safety property, not a rough edge: neither bypassing a host nor proxying it lifts the guard — only `internal_hosts` does.
- A refusal there names its own cause in the `X-Wardyn-Egress-Detail` response header and points at `internal_hosts`.
- The right column is not a promise of reachability: lifting the guard is necessary, never sufficient, because the dial still has to leave whichever hop takes it.
- That is why the bottom-right cell — bypass AND lift — is the working configuration where the sidecar can reach the endpoint itself.
- The top-right cell is the working one where the corp proxy is the route; the recipes below say which to use.

> [!WARNING]
> **A bypass entry helps only if `wardyn-proxy` itself can resolve and reach the name.**

- A bypassed name is resolved and dialled by the proxy, not by your corporate proxy, so a name that only the corporate proxy can resolve fails there.
- A lookup from inside the sandbox proves nothing about this: on Kubernetes the sandbox has no DNS by design.
- With an upstream configured, the only names the proxy resolves in order to dial are the bypassed ones.
- It still looks up every other name for its address guard, and a failed lookup there denies nothing.
- So a `builtin:resolve-failed` row that carries `via: direct` and a `cause` saying the name is on the upstream proxy's bypass list and did not resolve at the proxy is that case.
- It is not your corporate proxy failing to find the name.
- Either fix the proxy's own resolution, or take the name off the bypass list so the corporate proxy resolves it.
- If neither hop can resolve and reach the name, the estate needs a route, not a configuration change.
- An estate whose corporate proxy is the only route to the private range is the second kind above.
- It has nothing to put on the bypass list, and a bypass entry there fails exactly as described.
- The proxy says the same at startup, once per AWS SSO injection host the bypass list does not cover.
  - On Kubernetes: `kubectl -n "$WARDYN_NS" logs wardyn-proxy-<run-id>`, with `$WARDYN_NS` the namespace the run's pods are in.
  - It says: "a bypass entry helps only if wardyn-proxy itself (not the sandbox) can resolve and reach the host; if neither hop can, the estate needs a route, not a configuration change".

#### No bypass, with `internal_hosts`

- the guard lifts and the HOSTNAME is handed to the corp proxy (`rule_source: site-config:internal-host`); whether that proxy will `CONNECT` to a private address is the estate's own routing.
- Where it will, this cell is the working configuration.
- Where it will not, the bypass moves the dial to this sidecar, which is what the bypass is for.

### Phase B: the SSO/Bedrock MITM lane and the upstream proxy

- Phase B (`WARDYN_AWS_SSO_PROXY_INJECT=on`, the default — see [ENV.md](ENV.md); `off` was removed, see "[Removed in 0.10.0](#removed-in-0100)" below) terminates and re-originates `portal.sso.<region>.amazonaws.com` inside the `wardyn-proxy` sidecar to inject a captured AWS SSO session on the wire.
- That re-origination is a forward dial like any other in this section, not a separate lane with its own rules: it is governed by `upstream_proxy_url`, `upstream_proxy_no_proxy` and `internal_hosts` exactly as above.
- On a private-endpoint estate it needs the same configuration a VPC-endpoint Bedrock deployment does:
  - bypass plus lift where the sidecar can reach the endpoint itself;
  - lift alone where the corporate proxy is the route (see "[Bedrock on a private endpoint](#bedrock-on-a-private-endpoint)" below).

> [!IMPORTANT]
> **The invariant, stated once:** the sandbox's dials — and the sidecar's forward dials on the sandbox's behalf, MITM re-origination included — follow `SiteConfig.upstream_proxy_url`; wardynd's own dials follow `WARDYN_DAEMON_PROXY_URL` ("[wardynd behind a corporate proxy](#wardynd-behind-a-corporate-proxy)", next).
> Every outbound path belongs to exactly one of those two, so a new path that dials must say which.

- See [docs/adoption/aws-sso-mitm-upstream-proxy.md](adoption/aws-sso-mitm-upstream-proxy.md) for what the code does today.

> [!WARNING]
> **A TLS-intercepting corporate proxy needs its CA on both sides of this lane, asymmetrically.**

- Every sandbox image bakes `corp-ca.pem` at build (`install_mitm_ca`, "[Corporate TLS-inspection root](#corporate-tls-inspection-root)" below), but the `wardyn-proxy` image carries a corporate CA only if one was staged at its own build.
- Otherwise it trusts one only through `WARDYN_TRUSTED_CA_FILE` ([ENV.md](ENV.md)).
- Unset, the re-origination's re-dial fails `x509: certificate signed by unknown authority`, filed as the same bare `builtin:dial-failed` as every other dial failure in this section.
- The sandbox's error text and the decision row's cause drop the issuing CA's name, and a name-constraint refusal's names, for every host, so an unknown-authority failure does not say which CA is missing; the proxy's own log keeps the masked text.

**Reading the audit rows for this lane.**
Three things in a run's audit trail say which hop its connections took and why one died, and the proxy's log adds a fourth.

- **`run.upstream_proxy.resolve` says whether an upstream proxy was in effect for the run.**
  - Dispatch writes it while building the run's proxy config, and a revive writes it again when it refreshes that config.
  - `in_effect: true` (outcome `success`) means the run's proxy config carries an upstream URL.
  - `in_effect: false` with `reason: not-configured` (outcome `success`) means none is configured, so an absent row means the dispatch failed before that point.
  - `in_effect: false` with `reason: no-network` (outcome `success`) means a No network run, which never uses one.
  - `in_effect: false` with `reason: not-sent-to-runner` (outcome `success`) means a run on a person's runner, never sent the organisation's upstream; a Docker runner's `--upstream-proxy` shows as the proxy's `builtin:upstream-proxy` row.
    - The organisation-side proxy for its `via_org` destinations writes its own row each time it is built (`in_effect: true` when the site's upstream resolves), then a `builtin:upstream-proxy` row.
  - `in_effect: false` with outcome `failure` means the site names an upstream proxy that could not be resolved, so the run does not go ahead: a dispatch fails the run (a `run.dispatch` failure row with reason `upstream_proxy_unresolved`) and a revive is refused with that reason.
    - `site-config-read-error` says the site config could not be read, so whether an upstream is configured is unknown; `secret-read-failed` (the store was unavailable, the value did not decrypt, or the read was cancelled), `secret-not-found`, `reserved-secret-name`, `no-secret-store`, `unsupported-scheme` and `unloadable-upstream-url` say one was configured and could not be used.
    - Fix the upstream proxy URL, or its secret, in Site settings, then start or revive the run again.
    - `upstream-url-host-refused` is the exception: the URL was delivered, not dropped. A proxy given it refuses its config, so a dispatched run does not start and a revive is refused.
  - `in_effect` says what the run was given.
  - Which hop carried one connection is `via`.
- **`via` on an `egress.allow` row says which hop carried that connection**: `upstream-proxy` or `direct`, a class and never an address.
  - A bypassed name reads `direct` even with an upstream in effect.
  - The allow of a CONNECT tunnel the proxy terminates itself (this lane's CONNECT) carries no `via`, because it dials nothing; the allow of the request the proxy then forwards through that tunnel does.
  - The failure rows carry it too.
- **`builtin:tunnel-failed` is a connection Wardyn allowed, that opened, and then died.**
  - The `egress.allow` row stands (the dial succeeded and the sandbox was told `200 Connection Established`) and one `egress.deny` follows it, never `builtin:dial-failed`, which says the tunnel never opened.
  - Its `cause` is a fixed sentence beginning:
    - `tunnel first bytes:` when the dialled hop answered a TLS hello with something that was not TLS, for example `HTTP 503`.
      - Or it wrote an HTTP response before the sandbox sent a byte, or reset or closed without answering, or the sandbox closed before any reply.
    - `tunnel tls handshake:` when the hop's whole answer to the TLS hello was a TLS alert, with its description number when that byte arrived.
    - `client tls handshake (sandbox to wardyn-proxy):` followed by the error, when the sandbox's TLS handshake with the terminating proxy failed after it sent at least one byte; for example a client that does not trust the CA the proxy signs with.
  - From the hop the cause carries only a strictly parsed three-digit status code or an alert's description number, never the status line's reason phrase, whichever hop it is.
  - A tunnel the sandbox opened with a TLS hello is no longer handed a first answer from the hop that is not a TLS record.
  - It is refused, nothing is relayed, and the sandbox sees the connection close.
  - A tunnel the sandbox opens with anything other than a TLS hello (ssh over 443, plain HTTP, a websocket upgrade) is relayed untouched.
  - A tunnel that carried an answer leaves no row, and neither does one the sandbox never wrote into, unless the hop spoke HTTP first.
  - The row is not counted on `wardyn_egress_denies_total` and the console reads it as `failed`, as it does `builtin:dial-failed`.
  - See [AUDIT-ACTIONS.md](AUDIT-ACTIONS.md) for the row.
- **On an AWS endpoint (the SSO portal or Bedrock) the proxy answers the SDK with a modelled JSON error body, and for a dial, vet or credential-refresh failure now also logs it.**
  - The proxy's log carries `proxy error returned to the sandbox` with `msg`, `status` and `err` (the masked, topology-redacted error), so `kubectl -n "$WARDYN_NS" logs wardyn-proxy-<run-id>` shows what the SDK was told.

### wardynd behind a corporate proxy

- Everything above this point in this section — `upstream_proxy_url`, `upstream_proxy_no_proxy`, `SiteConfig`, the Phase B MITM re-origination just above — is the **sandbox's** egress hop.
- It governs what a run's own outbound traffic sees, compiled into the `wardyn-proxy` sidecar's config at dispatch.
- It has nothing to do with **wardynd's own** outbound calls: OIDC discovery/JWKS at boot, the audit webhook sink, GitHub App token minting, AWS SSO `CreateToken` renewal, and Entra directory sync.
- Those five calls all ride the process's shared `http.DefaultTransport`.
- Go's `net/http` honors the standard `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` variables **process-wide** — including inside the Kubernetes client, so a mistyped `NO_PROXY` on a k8s deployment can take the control plane's own API access down with it.
- That is why those three variables are documented as unsupported for wardynd's runtime environment (see [`docs/ENV.md`](ENV.md)'s `HTTP_PROXY` row) rather than a supported knob.
- `WARDYN_DAEMON_PROXY_URL` (+ `WARDYN_DAEMON_NO_PROXY`) is the supported, scoped replacement.
- It sets `http.DefaultTransport.Proxy` directly at boot (`installDaemonProxy`, beside the same-shaped `WARDYN_TRUSTED_CA_FILE` trust-tier knob), so it reaches exactly wardynd's five outbound consumers above and nothing else.
- The Kubernetes client builds its own transport (unaffected) and the Docker client speaks a unix socket (unaffected).
- Unset leaves the transport untouched (`ProxyFromEnvironment` still applies if you set the standard variables yourself — unsupported, not rejected).

**The bypass list defends itself.**

- Wardynd auto-appends these hosts to `WARDYN_DAEMON_NO_PROXY` before applying it, because a wrong list is exactly the outage this knob exists to prevent:
  - `KUBERNETES_SERVICE_HOST` (the in-cluster API server address);
  - the `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE` host when one is configured (a kind Service in a test walk must never be dialed through a corporate proxy);
  - the `WARDYN_OIDC_INTERNAL_ISSUER` host when one is configured (a cluster-internal issuer wardynd itself dials at boot, before SiteConfig or any other runtime read exists);
  - the link-local credential endpoints `169.254.169.254`, `169.254.170.2`, `169.254.170.23`, `fd00:ec2::23` and `fd00:ec2::254` (EC2 instance metadata, the ECS task role and the EKS Pod Identity agent).
- Every boot that sets a proxy logs one line naming the proxy host (never any embedded credential — `WARDYN_DAEMON_PROXY_URL` refuses to start if the URL carries `user:pass@`) and the effective bypass list. A proxy that needs a username and password goes in a file named by `WARDYN_DAEMON_PROXY_SECRET` instead ([ENV.md](ENV.md#wardyn_daemon_proxy_secret)); setting both variables refuses boot:

```
grep 'daemon egress proxy configured' <logs>
```

- A malformed `WARDYN_DAEMON_PROXY_URL` (not `http://`/`https://`, no host, or an embedded credential) refuses boot rather than silently falling back to direct — same posture as `WARDYN_TRUSTED_CA_FILE`.

A server-run egress proxy that cannot reach the control plane keeps up to 50,000 decisions (28 MiB) in its temporary directory and sends them later, with their own times. A batch refused `401` while its run token is lapsed is retried and then kept the same way. Where it cannot write there, or `wardyn-decision-spool` there is a link or another account's, it keeps nothing and reports what it dropped. Decisions kept when the container is removed are lost.

### Control-plane to proxy TLS

- Every run's `wardyn-proxy` sidecar calls `wardynd` for everything it does on the run's behalf, and one of those calls — `GET /api/v1/internal/injection/{grant}` — answers with a credential **value**.
- That hop is TLS on every install shape except a loopback-only local one, and the proxy trusts exactly one root for it.
- **wardynd's end.**
  - On first boot `wardynd` mints an internal CA (ECDSA P-256, ten years) and stores it in the secret store as `wardyn-internal-ca`, beside its signing key.
  - It is age-encrypted in Postgres, in every backup that carries the signing key, reserved from the secrets API and from every grant.
  - At each boot it signs a serving certificate for the host of `WARDYN_CONTROL_PLANE_URL` — the exact name every proxy dials — and serves `/api/v1/internal/*` and `/healthz` on `WARDYN_INTERNAL_LISTEN` (default `:8443`, TLS 1.3 only).
  - A bind failure ends the daemon.
  - The console listener (`WARDYN_LISTEN`) is unchanged.
- **The proxy's end.**
  - Dispatch puts the CA's public certificate in each run's sealed proxy config (`control_plane_ca_pem`).
  - It is written to the proxy's stdin by the docker driver, the k8s driver's per-run Secret, staged by a nonroot init container into an owner-only file the sidecar reads via `-config`.
  - That is where the per-run MITM CA already travels.
  - The proxy trusts that certificate and nothing else for every control-plane call: the resolve, mints, token renewal, decisions, approvals and uploads.
  - Not the system roots, and not `WARDYN_TRUSTED_CA_FILE`: that bundle is for egress, because a TLS-inspecting box sits between the proxy and the internet, never between the proxy and `wardynd`.
  - A wrong CA, a wrong name, or an https URL with no CA fails the call closed — at startup, the proxy does not start.
- **"Local", precisely.**
  - `http://` is accepted only when the URL's host is `localhost`, an address in `127.0.0.0/8`, or `::1` — matched literally, with no DNS lookup.
  - `wardynd` applies the rule at boot and the proxy at start (one function, `hoptls.CheckURL`); anything else is refused with the fix in the message.
  - `host.docker.internal` is not local: those bytes cross a bridge or the Docker Desktop VM boundary.
- **Per install shape.** Nothing to configure on any of them:

  | Install | `WARDYN_CONTROL_PLANE_URL` | Notes |
  |---|---|---|
  | Helm (`k8s.enabled`) | `https://<release>.<namespace>.svc.cluster.local:8443` | Service port `internal` (`service.internalPort`); the chart's NetworkPolicy grants it to run proxies |
  | Compose, Desktop, m′ | `https://wardynd:8443` | on `wardyn-internal`; never published to the host |
  | Host mode ([`scripts/run-host.sh`](../scripts/run-host.sh)) | `https://host.docker.internal:8443` | `wardynd` binds `:8443` on the host |

- **Checking it.**
  - `/healthz` reports `"proxy_hop_tls": true`, and `wardynd` logs `proxy-facing TLS listener (internal CA)` with the address at boot.
  - A local install reports `false` and logs a warning naming the loopback URL.
- **Rotation.**
  - The CA is replaced at boot once less than a year of its validity remains.
  - Runs dispatched under the old CA then fail closed on their next control-plane call and must be relaunched.
  - To rotate early, stop `wardynd`, delete the row (`DELETE FROM secrets WHERE owned_by = '' AND name = 'wardyn-internal-ca';`) and start it again.
- **The ground-truth ingest rides the same hop.**
  - `wardyn-tetragon-ingest` posts its audit-write-only bearer (`aud=wardyn-groundtruth`) to `WARDYN_CONTROL_PLANE_URL` = `https://wardynd:8443` and trusts wardynd's internal CA alone.
  - `wardynd` publishes that CA's public certificate at boot as `control-plane-ca.pem` beside `WARDYN_GROUNDTRUTH_TOKEN_FILE` (compose: the shared `groundtruth_token` volume), and the ingest reads it from `WARDYN_CONTROL_PLANE_CA_FILE`.
  - The ingest applies `hoptls.CheckURL` too, and refuses to start on a non-loopback `http://` URL or an `https://` URL with no readable CA file; a server its CA did not sign gets no request.
  - It reads the CA once, so restart it after a CA rotation.
- **The console listener refuses the internal surface.**
  - While the internal listener runs, `WARDYN_LISTEN` answers every `/api/v1/internal/*` request with the same `404` the internal listener gives a console route (under `WARDYN_BASE_PATH` too).
  - So a run token or the ground-truth bearer is only ever accepted over the pinned hop, and an Ingress or reverse proxy in front of the console exposes none of that surface.
  - A local install (loopback `http://` control plane) has no internal listener and keeps serving it on the console.
  - Every shipped caller dials `WARDYN_CONTROL_PLANE_URL`, the internal listener: each run's proxy (both runners hand it that URL in its sealed config, and brokered sidecar uploads go through the proxy) and the ingest.
  - The proxy authenticates to `wardynd` with its run token (bearer, plus its run's SPIFFE certificate when WARDYN_INTERNAL_MTLS is on — [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) B6).

### Serving the console under a sub-path

- To put Wardyn behind a reverse proxy at a sub-path next to another application (`https://host.example.com/wardyn/`), set `WARDYN_BASE_PATH=/wardyn` (Helm: `basePath: /wardyn`).
- Unset, everything stays at the host root exactly as before.
- **The proxy forwards the path unchanged.**
  - `wardynd` mounts the console, the API, `/auth/login`, `/auth/callback`, `/healthz`, `/readyz` and `/metrics` under the prefix and answers 404 for everything outside it, so a rule that strips the prefix breaks every request.
  - nginx: `location /wardyn { proxy_pass http://wardynd:8080; }` (not `location /wardyn/` — `wardynd` itself 404s `/wardynx/…`, so the bare-prefix location matching the daemon's own segment check is what makes `https://host.example.com/wardyn` reach the console) — no trailing slash or URI on `proxy_pass`.
  - WebSocket upgrades (the terminal) need the usual `Upgrade`/`Connection` headers.
- **One bundle, any prefix.**
  - The console is built with relative asset URLs.
  - `wardynd` writes the base into the `index.html` it serves (an attribute, not an inline script — the CSP is unchanged) and the console builds every API, sign-in, terminal and recording URL from it.
  - A refresh on a deep link works.
- **Cookies** — the session, the sign-in cookies and the Azure DevOps sign-in's.
  - Over plain HTTP they are scoped to `Path=/wardyn`.
  - A session issued before the console moved under a base path (a same-host migration) carries `Path=/` and stays valid until it expires; signing out clears both.
  - Under TLS (see "[Console cookies under TLS](#console-cookies-under-tls)" below) they are `__Host-` cookies, which the browser only accepts at `Path=/`, so the neighbouring application on the same host receives them too.
  - That gives it nothing new: it shares the console's origin, so its pages can already call the console's API with them attached.
- **SSO.**
  - Register and set `WARDYN_OIDC_REDIRECT_URL` under the base (`https://host.example.com/wardyn/auth/callback`); boot refuses one outside it, naming both variables.
  - The Azure DevOps callback is derived from it and carries the base itself.
- **Health checks** move with the prefix: `/wardyn/healthz`, `/wardyn/readyz`.
  - The chart's probes follow `basePath` or a `WARDYN_BASE_PATH` in `env`/`extraEnv`; a compose or external health check has to be edited by hand.
- **What stays at the root.**
  - The proxy-facing TLS listener (`WARDYN_INTERNAL_LISTEN`, the default `https` `WARDYN_CONTROL_PLANE_URL`) is not behind your reverse proxy, so runs keep dialling it at the root.
  - A plain `http://` loopback control-plane URL reaches the console listener instead, so it has to end in the base (`http://127.0.0.1:8080/wardyn`); boot refuses one that does not.
  - The CLI's `WARDYN_URL` and `wardyn-tetragon-ingest`'s control-plane URL point at the console listener too: include the base in them.
- **UI sandboxes.**
  - The shared-origin gateway (no `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE`) serves its enter and relay routes under the same prefix on its own listener, and `/healthz`'s `ui_sandbox.enter_url_template` and `ui_sandbox.enter_post_url` both include it — proxy that origin with the prefix too.
  - Per-run origins (host mode) are separate hosts and are unchanged.
- **Not detected.**
  - A proxy that strips the prefix is not refused at boot — nothing in a request says it was stripped; it shows up as 404s on every page.

### Console cookies under TLS

- The console sets these cookies. Write cookie-stripping, WAF and ingress rules from this list:

| Cookie | Set | Lasts |
|---|---|---|
| `wardyn_session` | At sign-in | The session |
| `wardyn_oidc_state`, `wardyn_oidc_nonce`, `wardyn_oidc_pkce`, `wardyn_oidc_widened`, `wardyn_oidc_silent`, `wardyn_oidc_return` | At the start of a sign-in | That sign-in (10 minutes at most), read once |
| `wardyn_oidc_reauth`, `wardyn_oidc_hint` | When a sign-in completes | Past the session; sign-out clears them |
| `wardyn_ado_state`, `wardyn_ado_nonce`, `wardyn_ado_pkce` | At the start of the Azure DevOps sign-in | That sign-in (10 minutes at most) |
| `wardyn_poidc_state`, `wardyn_poidc_nonce`, `wardyn_poidc_pkce` | At the start of an endpoint connection's OIDC sign-in | That sign-in (10 minutes at most) |
| `wardyn_az_state`, `wardyn_az_nonce`, `wardyn_az_pkce` | At the start of the Azure AI Foundry sign-in | That sign-in (10 minutes at most) |
| `wardyn_azcli_state`, `wardyn_azcli_nonce`, `wardyn_azcli_pkce` | At the start of the Azure CLI sign-in | That sign-in (10 minutes at most) |

- A sign-in whose cookies are stripped is refused at its callback, so a connection that depends on it cannot be set up.
- The UI-sandbox gateway is a separate listener and sets two cookies of its own, `wardyn_ui_sess` and `wardyn_ui_bind_<id>`.
  - Neither is a console cookie, and neither takes the `__Host-` prefix. [UI sandboxes](UI-SANDBOXES.md) gives their scope and lifetime.

- With secure cookies on (TLS served directly, or `WARDYN_TLS_TERMINATED`), each one is written as a `__Host-` cookie (`__Host-wardyn_session`, and so on): `Secure`, `Path=/` and no `Domain`, also under `WARDYN_BASE_PATH`.
- A browser refuses to store a `__Host-` cookie that breaks any of those rules, so no other host under the console's registrable domain can plant one.
- That includes a UI-sandbox app relayed on a sibling host, whose page script can set `Domain=` cookies the console receives.
- In this posture the console never reads the unprefixed names, so a planted `wardyn_session` is ignored rather than taken as a sign-in.
- **Plain HTTP keeps the plain names.**
  - A browser refuses `__Host-` and `Secure` cookies from a plain-HTTP origin, so with secure cookies off the console uses the unprefixed names, scoped to `WARDYN_BASE_PATH` when it is set.
  - Any host under the same registrable domain can then plant them: its page can sign the browser into the console as another account, or seed the sign-in's state.
  - Keep plain HTTP to a loopback or single-host install with nothing else served under its domain.
  - Anything other people reach belongs behind TLS.
- **The prefix does not separate a host from itself.**
  - Cookies ignore ports.
  - A path-mode UI-sandbox gateway on the console's own hostname (another port) receives the console's cookies.
  - The relay strips every `wardyn_*` cookie, `__Host-` spellings included, before the app sees the request, and drops any the app tries to set.
  - The relayed page's own script still runs on that hostname and can set a host-only `__Host-wardyn_session` there.
  - Only a gateway on a hostname of its own is out of that reach.
- The [threat model](../threatmodel/THREAT-MODEL.md)'s residual 18 carries both bounds.

### Corporate TLS-inspection root

- A TLS-inspecting upstream proxy — one that terminates and re-signs TLS with its own internal CA rather than relaying CONNECT bytes — is unusable with the published images out of the box.
- `wardynd`'s own outbound TLS (OIDC discovery, the GitHub App transport, the audit webhook sink), the `wardyn-proxy` sidecar's forwarding transport, and every sandbox's own TLS clients on a passthrough CONNECT tunnel all fail certificate verification.
- Each is checked against a root none of them trust.
- `WARDYN_TRUSTED_CA_FILE` closes that gap: a PATH to a PEM bundle of additional trusted roots, additive to the system roots, read once at `wardynd` boot ([ENV.md](ENV.md)).
- The file must hold certificates only — a private key or CSR exported alongside the root is refused at boot (`loadTrustedCA`).
- The bundle handed to the sidecar and the sandboxes is rebuilt from the parsed certificates, never copied from the raw file.
- It reaches all three processes: `wardynd` mutates the shared `http.DefaultTransport`; the proxy sidecar and every sandbox get the SAME bundle forwarded per run (`runner.ProxyConfig.TrustedCAPEM`, `runner.InstallSandboxTrustedCA`).
- Unset changes nothing.
- A file that does not exist, or whose content has no parseable certificate, refuses boot naming the var.

Delivery per install path:

| Install path | Delivery |
|---|---|
| compose | points it at a file under the `WARDYN_MANAGED_DIR:/etc/wardyn:ro` mount |
| the desktop tier | ships the PEM alongside `policy.json` in the same MDM payload ([DESKTOP.md](DESKTOP.md)) |
| the Helm chart's `trustedCA` value | bakes the PEM into a ConfigMap and wires the env var (`--set-file trustedCA=corp-ca.pem`, [chart README](../deploy/helm/wardyn/README.md)'s "Corporate CA trust") |

> [!WARNING]
> **Named ceiling, accepted rather than solved**: with the knob set, a run's sandbox env carries the corporate PEM even when Wardyn's own TLS-MITM is off for that run.
> So a BYOI base image missing every system CA-bundle path (`agent-run-lib.sh`'s `install_mitm_ca` warns "proxy-CA-only" in that shape) loses public trust for its OpenSSL-shaped clients (curl, Python, Ruby); the published images are unaffected.

- See [docs/adoption/corp-image-authoring.md](adoption/corp-image-authoring.md) and [docs/ENVBUILD.md](ENVBUILD.md#base-image-trust-byoi).
- Not a `SiteConfig` field: boot-time operator posture, never a live API write, never agent-reachable — [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) residual #28.

- On a laptop runner the runner's bundle sets `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `AWS_CA_BUNDLE` and `GIT_SSL_CAINFO` only where nothing is set.
- So a component's value for one of them wins there, and that toolchain never sees the runner's CA.
- On the organisation's path the platform sets them first and a component's value is dropped (`run.component_config.drop`).
- Either way the run only narrows its own sandbox's trust.

### A name the proxy cannot resolve

- The same DNS failure is answered by lane: `403` with `X-Wardyn-Reason: egress_denied` on the forward lane, and `502` `upstream_unreachable` on the brokered lanes (`500` on AWS).
- The forward lane's `X-Wardyn-Egress-Reason` still says `builtin:resolve-failed`, so that header is the one to read.
- Neither answer is policy: check the sandbox's DNS, not the allowlist.

### Egress redirects: two tiers

- `egress_redirects` is a list of `{from, to, token_secret_ref, token_integration_ref, ecosystem}` entries.
- Each substitutes a public/upstream URL or host for a corporate-internal one in every run's egress, with an optional token injected proxy-side as a Bearer credential for `to`'s host (the sandbox never holds it).

- The egress entry a redirect adds is scoped to `to`'s **port**: the one `to` spells, else the default of its scheme (`80` for an explicit `http://`, `443` otherwise).
- That is the same port its TLS termination and token injection use.
- So a `to` on a literal IP is never trusted on some other port of that address.
- Reach the mirror on a different port by naming that port in `to`.

- A redirect's `from` and `to` take no userinfo, query string or fragment. A save with one is refused, naming the field and the part, never the value.
- Registry authentication goes through `token_secret_ref` or `token_integration_ref`, injected proxy-side, never through userinfo, a query string or a fragment.
- A redirect stored before this rule is not used: no run, export or probe carries it, and reads show it with those parts removed and a `?redacted` marker.
- Such an ecosystem row's public registry hosts are denied on every run, even under `allow_all_egress`; a valid ecosystem row only takes them off the allowlist. Each run whose allowlist names one records `run.artifact.redirect` with outcome `denied`, and the `artifact_repo` setup check warns.
- An unrelated save keeps the row as read. Save it again with a plain URL to repair it. A file applied with `wardyn site-config set` or by MDM that still holds such a URL is refused whole.
- Rotate any registry credential ever stored in a redirect URL: older audit rows are not rewritten.
- It replaced the old `artifact_overrides` map (one entry per package ecosystem) because a corporate estate redirects container registries and internal appliances too: a list of From → To pairs over any URL, host, or IP.
- The token comes from either of two places, mutually exclusive — a row setting both is rejected.
- `token_secret_ref` names a bare secret directly.
- `token_integration_ref` instead names an [**Integration**](operations/integrations.md) to take the token from: the integration owns the system and its credential, the redirect owns rerouting a public endpoint to it.
- An integration also supplies its `proxy_header` header and format, so a feed that authenticates with something other than `Authorization: Bearer` can.
- The credential is the secret that delivery names, whatever role the row gives it.
- There is no UI control for picking an integration here yet; the seam is usable today via `PUT /site-config` and `wardyn site-config set`.
- On a run that uses the per-person Azure DevOps lane, a redirect whose `to` is one of that lane's hosts (a package feed on `pkgs.dev.azure.com`, say) is applied without its token: the person's own token serves that host, and the run's audit shows `run.artifact.redirect` with outcome `denied`. Runs that do not use the lane keep the redirect's token.

What you get depends on whether `ecosystem` is set:

| `ecosystem` | Egress substituted | Token injected | Per-tool config file |
|---|---|---|---|
| `npm` \| `pip` \| `cargo` \| `maven` \| `go` \| `nuget` | 🟢 yes | 🟢 yes | 🟢 yes |
| empty (**network only**) | 🟢 yes | 🟢 yes | ⛔ no |

- An ecosystem row gets the per-tool config file `EmitArtifactConfig` ([`internal/hostrules/hostrules.go`](../internal/hostrules/hostrules.go)) writes at dispatch — `.npmrc`, `.config/pip/pip.conf`, `.cargo/config.toml`, `.m2/settings.xml`, `GOPROXY`/`GOSUMDB`, or `.nuget/NuGet/NuGet.Config` — on top of the egress substitution and token injection every redirect gets.
- A run gets these for the ecosystems its allowlist names, by a public registry host or the mirror's own. A file already at that path is kept beside it as `<file>.wardyn-saved`, or `.wardyn-saved.2` and so on if that name is taken. If it can't be kept, it stays as it is, the run's log names it, and that tool gets no mirror.
- For the other ecosystems, a run that can still reach an unlisted host (`first_use_approval` in a review mode, or `allow_all_egress`) gets the file only where none exists, plus the Go variables; any other run gets nothing.
- When a home is used again, such as a kept macOS VM's, a run that gets the file refreshes one Wardyn wrote and nobody changed, so it follows a changed mirror.
- Wardyn records what it wrote under `~/.wardyn/mirror-files`. A file with no record, such as one from an earlier release or after that record could not be saved, stays as it is, and the run's log says so once. To have Wardyn write it again, move the file away and start a run that gets it.
- The sandbox half of both rules needs agent images of the same release.
- A `maven` row's `.m2/settings.xml` also names the run's proxy for `http` and `https` (in the reported case, Maven 3.9's native transport did not use the proxy properties in `MAVEN_OPTS`). Without one, a run that found Maven or Gradle, or has no scan, gets a proxies-only file where none exists. The full image's global settings name `wardyn-proxy:3128`; with another proxy URL, a user's own proxy-less `settings.xml` needs its own `<proxy>`. A Maven from `mvnw` or SDKMAN reads only the user file.
- The env-as-code export carries the same settings in the form a project opened outside Wardyn reads: `.npmrc`, `.cargo/config.toml` and `NuGet.Config` in the project, `GOPROXY`/`GOSUMDB` and `PIP_INDEX_URL` in `devcontainer.json`, and `.m2/settings.xml` for the user to pass to Maven (the exported `AGENTS.md` says how).
- Several rows can share one `ecosystem` (pip, go and maven name two public hosts, cargo three). Each public host has a role: the first (`registry.npmjs.org`, `pypi.org`, `repo.maven.apache.org`, `proxy.golang.org`, `api.nuget.org`) is the **index**, and a row whose `from` is the index names the mirror in the config; the others are download or checksum hosts and never do. Cargo's index is `index.crates.io`; `crates.io` still names the mirror when no row for `index.crates.io` is configured. With no index row configured at all, the last row does. If the index row is refused (see the credential rule below, or a second port on that run), that ecosystem gets no tool config and no `GOPROXY`/`GOSUMDB`; an earlier download-only row keeps its egress entry and token but is not made the index. A row refused for a second port on a run adds no entry for it, and its ecosystem's public hosts are denied on that run, whatever the run's egress policy, unless another row gives the ecosystem a mirror on it.
- A `go` redirect keeps Go's checksum database on, reached through the mirror: `GOSUMDB` is `sum.golang.org <to>/sumdb/sum.golang.org`, so the mirror must proxy that path.
- A mirror that cannot proxy it sets `go_checksum_db_off` on its redirect, which writes `GOSUMDB=off` for runs through it: modules it serves are then trusted without a check against `sum.golang.org`, and only `go.sum` still protects. Keep each repository's `go.sum` committed. With several `go` rows, the last one that is used decides: a row that is inert, refused for a credential that conflicts with an earlier row's on the same host and port, or refused on a run for a second port decides nothing, and a run with no go mirror writes no `GOSUMDB` at all.
- Setting `go_checksum_db_off` is accepted only on a `go` row and is recorded in `site_config.write` as configured. The `artifact_repo` setup check warns when verification is off, or may be off, for some run: it is in effect off for some kind of run (no run, as in the workspace export; a run that reaches only the Go registries; a run that reaches every redirected registry), and names the `go` redirect that sets the flag and the mirror it affects, which can be different rows. Which rows a run uses can depend on the registries it reaches (a second port of a host), so a `go` row that sets the flag and that none of those kinds of run reports is listed as "may be off depending on run egress" and names that redirect, not a mirror. The check states this beside an unusable redirect (userinfo, query string or fragment) when both apply. The fix is to ensure the mirror proxies `/sumdb/sum.golang.org`, then clear `go_checksum_db_off` on the redirect the check names.
- Two token-bearing redirects to one host and port with different `token_secret_ref` or `token_integration_ref` values are not both applied: the later one is refused with a denied `run.artifact.redirect` audit row (`reason: credential_conflict`). It gets no mirror entry, no tool config and no token; its public hosts stay off the run's allowlist and, under allow-all egress, are denied unless an earlier row gives that ecosystem a mirror on the run. Give each feed its own host, or the same token.
- A network-only row (empty `ecosystem`: a container registry, an internal appliance, a bare host or IP) gets the network half only: host substituted into the run's egress allowlist, token injected proxy-side.
- **No config file is written**: there is no `.npmrc` equivalent for an arbitrary host, so the workspace still needs telling to pull from the mirror.
- Examples: `docker login` against the internal registry, an appliance client's own config.
- Otherwise a run reaches an allowed, credentialed host that nothing in the sandbox asks for.

> [!WARNING]
> **A network-only row also has a third effect the two columns above don't show: it denies its own `from` host outright, in EVERY run, not only a run this redirect otherwise covers.**

- `appendNetworkRedirectDenials` ([`internal/api/workspace_egress.go`](../internal/api/workspace_egress.go)) appends every network-only row's `from` to `policy.DeniedDomains` unconditionally on every dispatch ([`internal/api/runs_dispatch.go`](../internal/api/runs_dispatch.go)), unlike the substitution and the token plan, both of which are scoped to a run that actually reaches one of the redirect's public hosts.
- Deny beats `allow_all_egress`, so this closes the public route even for a run the redirect's substitution never touches.
- That is the intended protection against an allow-all Record session reaching the public host the redirect was configured to steer away from.
- But it also means a redirect an operator scoped narrowly still costs every OTHER run that public host, with neither the `to` host nor the token to show for it.
- The UI labels these rows `network only` so the gap stays visible.
- **A `to` that is a literal IP** — the normal shape of a private endpoint — is trusted as an egress target for the runs the redirect covers.
- That holds on every path the proxy vets: the opaque tunnel, the TLS-terminated token-injection path, and the git/PAT brokers alike.
- It shows in the audit trail as `rule_source: site-config:egress-redirect` rather than a generic policy allow.
- The trust comes from the exact allowlist entry the substitution writes, so it is scoped to those runs, to that address, and to **one port**.
- `substituteArtifactEgress` writes `net.JoinHostPort(hostrules.HostOf(r.To), redirectPort(r.To))`, a PORT-QUALIFIED entry, and `Policy.AllowsLiteralIP` matches it on that port only.
- That port is the one `to` spells, else the default of the scheme `to` spells (`80` for an explicit `http://`, `443` otherwise), which is the SAME port the redirect's TLS-MITM/token-injection half is scoped to.
- A bare address would have matched EVERY port instead, so a `to` of `https://10.40.2.11:8443/` used to trust `10.40.2.11:22` and `:5432` as well.
- A mirror reached on some other port needs that port in the `to`, exactly as the token injection has always required.
- A run the redirect does not cover is refused, and a `denied_domains` entry still wins.
- `test-redirect` understands the shape too (`redirectProbeTo`): it dials the `to` address while presenting the `from` hostname for TLS, because a private endpoint's certificate names the public host.
- Probing the address directly failed verification and reported a correct configuration as broken.
- It speaks the protocol the stored `to` names, never the one `from` happens to be spelled with: only `to` knows whether the mirror serves TLS or cleartext on that port.
- It dials the port `to` names, which is the one `to` spells, else the default of the scheme `to` spells (`80` for an explicit `http://`, `443` otherwise).
- A `to` whose port is not a decimal 1-65535 is refused at `PUT /site-config` rather than silently read as `443` by one reader and rejected outright by another.

### Git push confinement and content rules

Two independent controls sit on the brokered git lanes (`github_token`, `git_pat`), and an operator tuning one must not assume it moves the other.

- **WHERE a push may land.**
  - Branch-namespace confinement — ONE var, `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS` (#203 folds the former, standalone `WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS` into its `{app,pat}` scope): App lane on by default, `git_pat` lane (the `pat` scope) off by default — see [docs/ENV.md](ENV.md) for the row.
- **WHAT a push may touch.**
  - `push_rules` (`deny_paths`, `max_inspect_pack_mib`) — a policy field, not an env var, set per run.
  - An operator ceiling that sets `push_rules` is a floor, not a cap: an unset proposal inherits it wholesale, `deny_paths` is unioned with the ceiling's, and `max_inspect_pack_mib` is capped only when the ceiling's value is non-zero.
  - See [docs/POLICIES.md](POLICIES.md#push_rules--pushrulesspec) for the field reference, the pattern language, and what the inspector can and cannot see.

The residuals an operator should plan for:

- **A push over the inspection ceiling is refused, not held**.
  - The remedy is raising `max_inspect_pack_mib` (bounded 0..64 at write time), never a console approval, because holding would ask a person to approve a push nobody inspected.
- **`ssh_key` is ungovernable by construction.**
  - git's own SSH transport has no broker seam, so `push_rules` cannot be enforced on it.
  - A policy that sets `push_rules` while `ssh_key` is the run's only git-capable grant is legal but graded a medium-risk item in the policy's risk grade (the Policies screen's safety meter, and preflight's `risk_assessment`) rather than blocked.
- **On `git_pat`, only WHERE is behind a switch.**
  - Branch-namespace confinement on the `git_pat` lane is off by default and needs the `pat` scope of `WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS`; `push_rules` applies to every `git_pat` push whatever that scope is set to.
  - Neither changes the PAT itself: it keeps whatever scope the operator issued it with.
- **A first push to a new branch enumerates the whole new tree.**
  - Under branch-namespace confinement the pushed commit's parent stays on the forge, so the pack holds nothing to diff against.
  - Every root file is named whether changed or not, and every untouched directory, symlink or submodule arrives as an opaque entry.
  - When the forge is GitHub, a matched entry the pack does not carry is compared with the parent commit's trees through GitHub's REST API (the run's own credential for the lane, trees only).
  - A legitimate rename, restore or directory move passes.
  - Only an add, change, move or restore under a denied path is refused.
  - That comparison cannot run on a `git_pat` grant to a non-GitHub forge, when no parent counts, or when a read fails, times out or needs more than 64 reads.
  - There, any matched entry the pack does not carry refuses the push, including every root file.
  - So `deny_paths: ["Makefile"]` on a GitLab PAT refuses every push to a repo that has a Makefile.
  - See "What the rules see, and what they do not" in [docs/POLICIES.md](POLICIES.md#push_rules--pushrulesspec).

### How the proxy caches DNS answers

- The run's proxy keeps each host's answer from its last successful lookup for a flat 30 seconds, whatever the record's TTL. The resolver the proxy uses does not report record TTLs, so a record that changes sooner is not seen until the 30 seconds end.
- Every use of an answer, cached or fresh, goes through the same [IP guard](../threatmodel/THREAT-MODEL.md#42-the-unconditional-ip-guard-and-its-two-admin-authored-exceptions), so the cache saves the lookup and never admits an address the guard refuses.
- A failed or empty lookup is never kept.
- When a dial tries every address of a host and none opens, the proxy drops that host's answer and the next request looks it up again. It keeps the answer when the sandbox cancelled or disconnected or its own deadline ran out, and when an earlier address failed but a later one opened. A dead address can then be tried again for up to 30 seconds.
- The cache holds at most 4096 hosts. Past that it is emptied and starts again.
- One lookup is bounded at 10 seconds. The proxy's start-up lookup of the control-plane host has the same bound and is not cached; if it fails or times out, the proxy starts without that exclusion and refuses the internal-host lift and the redirect trust for an exact literal IP for every address (see Internal hosts, below).

### Internal hosts

- The proxy's unconditional private/loopback/link-local/metadata/CGNAT/NAT64 [IP guard](../threatmodel/THREAT-MODEL.md#42-the-unconditional-ip-guard-and-its-two-admin-authored-exceptions) (`isBlockedIP`/`VetHost`, [`internal/egress/proxy/policy.go`](../internal/egress/proxy/policy.go)) denies a literal or resolved private-range address *regardless of policy* — the SSRF/ DNS-rebinding defense L2 exists for.
- That also made an in-cluster service name, `registry.corp.internal`, or any internal hostname on RFC1918/CGNAT space unreachable even when the allowlist named it.
- `internal_hosts` is a list of `{host_suffix, cidrs}` entries on the same `SiteConfig` document.
- Each declares a hostname (matched by label suffix — `host_suffix` itself, or any host ending in `.`+`host_suffix`) whose resolved/literal address is *lifted* out of the private-IP guard, scoped to `cidrs`.
- When `cidrs` is empty, the scope is the full RFC1918 + `fc00::/7` + 100.64.0.0/10 liftable range, bounded by `host_suffix` alone.

> [!IMPORTANT]
> **Leave `cidrs` empty — that is the default, and it is the right one.**

- A laptop's corporate resolver answers a private-endpoint name into CGNAT space; inside the VPC the SAME name resolves to the endpoint's ENI address, in the VPC's RFC1918 range.
- A `cidrs` list drawn from the operator's own machine misses the range the SANDBOX resolves into, and the 403 looks like no entry was declared.
- A refusal that names the range the sandbox's proxy resolved says so (below); one that cannot says the same thing to whoever hits it next:

> Leave `cidrs` empty unless you know the addresses the sandbox resolves. What
> your own machine sees for a private endpoint is usually not what the
> cluster sees.

- Loopback, link-local, the metadata address, other reserved ranges, and NAT64-embedded smuggling stay denied unconditionally regardless of `cidrs` — no entry can ever lift those.
- Every declared CIDR must still lie entirely inside the liftable set; `PUT /site-config` 400s one that doesn't (`0.0.0.0/0`, `169.254.0.0/16`, `127.0.0.0/8` are the obvious mistakes it catches).
- This lifts ONE thing: the SSRF builtin.
- The run's own policy allowlist (`allowed_domains`) still has to name the host separately.
- Two more exclusions apply automatically: an address on a subnet of the proxy's own interfaces, and the resolved control-plane (`wardynd`) host — the sidecar shares its Docker network with Postgres/Dex/the registry.
- On Kubernetes the interface's subnet is whatever the CNI's mask makes it, often the pod CIDR, so a pod IP may be excluded. A ClusterIP is off that interface and is not, apart from the resolved `wardynd` address.
- Here the operator has sandbox-side evidence.
- Use a WORKLOAD-SPECIFIC suffix (one Service's own name, never the bare `svc.cluster.local`, which reaches every Service).
- For a ClusterIP Service, set `cidrs` to that Service's ClusterIP as a `/32`, not the whole Service range.
- ClusterIPs share ONE cluster-wide range, so a Service-range CIDR lifts the whole cluster, control plane included.
- A pod-range scope fits only a headless Service (its name resolves to pod IPs), and only where the pod CIDR is not on the sidecar's own interface subnet.
- The lift applies wherever the proxy resolves a hostname for a direct dial — the sandbox's CONNECT/plain-HTTP path, the MITM path, and the `git_pat` PAT-broker lane (its forge host is grant-derived).
- So a declared suffix covering a self-hosted forge lets the brokered PAT reach it.
- The guard fires on a brokered git provider's host while the proxy holds its credential. Nothing is lifted by default: an operator lifts it per `host_suffix` and CIDR, and the refusal, its audit row and the `private_ip_refusals` setup check name both — `an operator may lift this guard for <host> with site_config.internal_hosts, scoped to <range>`.
- A lifted decision's audit `rule_source` reads `site-config:internal-host` instead of the default `policy:allowed`.
- [Self-hosted runner](operations/hybrid-laptops.md) proxies get them too (0.9.2); a revive drops undeclared ones.

> [!WARNING]
> **Not every `builtin:private-ip` refusal is liftable, and the 403 now says so.**

- `internal_hosts` lifts exactly one class — RFC1918/ULA/CGNAT private space.
- A host resolving to loopback, link-local (including the `169.254.169.254` metadata address), Azure's WireServer `168.63.129.16` (every port), multicast or unspecified space, a NAT64- or IPv4-compatible-embedded blocked address, or any other reserved range is refused **unconditionally**.
- No `internal_hosts`, `allowed_domains` or `egress_redirects` entry reaches it, in this run or a new one.
- The refusal's body names the class and prescribes nothing: there is nothing in site config to change.
- An agent resolving a name into that space is misconfigured or probing the host's metadata service.
- **The guard's memory of a refusal lasts one run.**
  - Once a hostname and port are refused `builtin:private-ip`, the run keeps refusing them for its life even if the name later resolves to a public address.
  - The remedy is the same (declare it under `internal_hosts`), and a fresh run re-resolves the name.

```json
{
  "internal_hosts": [
    { "host_suffix": "registry.corp.internal" }
  ]
}
```

- Add `cidrs` only for the Kubernetes in-cluster case above, once you know what the SANDBOX resolves — and scope the suffix to one workload, never the whole cluster:

```json
{
  "internal_hosts": [
    { "host_suffix": "svc-a.apps.svc.cluster.local", "cidrs": ["10.96.14.20/32"] }
  ]
}
```

(`10.96.14.20/32` stands for that Service's ClusterIP; a Service-range CIDR such as `10.96.0.0/12` would lift every ClusterIP in the cluster.)

### Bedrock on a private endpoint

- Two topologies, told apart by which hostname the endpoint's TLS certificate names.
- Get it wrong and the handshake fails on an SNI/cert mismatch.
- The SNI presented to the endpoint is the hostname the sandbox dialled (its own end-to-end TLS on a `bedrock_sso` run, or the proxy's re-dial on a bearer-injection run).
- The dispatch-layer wiring cannot see a TLS failure.
- **Private DNS enabled — a cert for the *public* host (the common shape).**
  - Leave the Bedrock provider's `bedrock.base_url` **unset** (Settings → Model providers).
  - The sandbox keeps dialling `bedrock-runtime.<region>.amazonaws.com`, so the SNI stays the public host the cert names; the estate's private resolver answers that name into 100.64.
  - Reach it by listing the public host in `internal_hosts` (lift the guard); leave `cidrs` empty (the default: the CGNAT range is in the liftable set), or name `100.64.0.0/10` only if you have confirmed the sandbox resolves into it.
  - List it, **only if the sidecar can itself resolve and reach it**, in `upstream_proxy_no_proxy` too (skip the corp proxy).
  - Nothing about the private address enters the TLS layer.
  - Which of the two estates you are on:
    - **The sidecar reaches the endpoint, the corp proxy does not.** Both fields.
    - **The corp proxy is the only route to the private range.**
      - `internal_hosts` only, nothing on the bypass list: the sidecar hands the hostname to the corp proxy, which resolves and dials it.
      - Putting the host on the bypass list there sends the dial from the sidecar, which has no route, and inference fails with `tcp dial: i/o timeout` while sign-in (a public host the corp proxy carries) works.
- **A cert for the endpoint's own name.**
  - Only when the endpoint's cert actually covers its `…vpce.amazonaws.com` name (private DNS disabled, or a cert issued for it) set the provider's `bedrock.base_url` to that hostname — then SNI and cert agree.

> [!WARNING]
> Pointing `bedrock.base_url` at the `vpce` hostname against a public-host cert is the trap: the sandbox presents the `vpce` name, the endpoint answers with the public-host cert, the handshake fails.
> The composed dispatch test proves the env vars propagate, not that TLS validates.

> [!WARNING]
> **The endpoint must not land on a wardyn-proxy sidecar's own subnet.**

- Every run's proxy refuses to dial any address on the subnet(s) it is itself attached to (`onOwnSubnetOrControlPlane`, [`internal/egress/proxy/egress_target.go`](../internal/egress/proxy/egress_target.go) — a deliberate SSRF invariant that `internal_hosts` cannot lift, on purpose).
- That covers EVERY subnet the sidecar's own interfaces sit on.
- That means both the fixed control-plane network below and the per-run network it shares with that run's agent.
- A PrivateLink endpoint that happens to resolve onto either would have every model call on the affected run(s) denied there instead.
- The SDK misreads the proxy's denial page as a malformed Bedrock response.
- That happens one dispatch at a time, never a clean failure.
- Nothing checks this at boot.
- Verify by hand that a PrivateLink endpoint's address falls inside neither the control-plane network's subnet (`WARDYN_INTERNAL_NETWORK`, `wardyn-internal` by default), nor Docker's default address pools (`172.17.0.0/16` through `172.31.0.0/16`, and `192.168.0.0/16`).
- For the pools, set `default-address-pools` in that daemon's `daemon.json` away from the endpoint's range, or use an endpoint outside them.
- Nor should it fall inside a Kubernetes cluster's pod CIDR.
- **The control plane is a second service.**
  - Profile-id and application-inference-profile models call `bedrock.<region>.amazonaws.com` (`ListInferenceProfiles`/`GetInferenceProfile`), which the provider's `bedrock.base_url` deliberately does **not** re-point (a PrivateLink endpoint is per-service).
  - On a fully-private estate that host also resolves into 100.64 and needs its **own** endpoint plus the same treatment as the data plane.
  - List `bedrock.<region>.amazonaws.com` (or a shared `amazonaws.com` suffix) in the same field or fields as the data-plane host, or a profile-id model fails on a control-plane call the data-plane override never touches.
- **A literal-IP data-plane host** on an estate where the sidecar dials it directly needs a **CIDR** `upstream_proxy_no_proxy` entry.
  - The suffix form matches hostnames only.
  - `internal_hosts` never admits a bare IP (an exact `allowed_domains` entry does, per the redirect literal-IP note above).
  - Prefer the hostname shape.
- **The AWS IAM Identity Center hosts cannot be re-pointed in production, so the settings that cover them are the routing ones.**
  - `oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com` are always the real AWS names.
  - No AWS SSO operation Wardyn uses is signed, so Wardyn could not tell a substitute from the real service, and `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE` is refused unless `WARDYN_ALLOW_TEST_ENDPOINTS` is set ([`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md), residual 45).
  - What covers them is how each side reaches the real name.
  - On the **sandbox** side, `upstream_proxy_url`, `upstream_proxy_no_proxy` and `internal_hosts` govern the dial exactly as for any other host.
  - A name that resolves into a private range needs `internal_hosts`, and a bypass entry only if the sidecar can itself resolve and reach it.
  - On the **daemon** side, `WARDYN_DAEMON_PROXY_URL` and `WARDYN_DAEMON_NO_PROXY` govern `oidc.<region>`, the host wardynd calls to renew a captured session at dispatch; the sandbox settings never reach that call.
- **`wardynd`'s own egress is a separate channel.**
  - `upstream_proxy_no_proxy`, `internal_hosts` and a provider's `bedrock.base_url` govern the **sandbox** proxy.
  - `wardynd`'s own control-plane calls — OIDC discovery, JWKS, the Entra directory connector, and `oidc.<region>.amazonaws.com` to renew a captured AWS SSO session at dispatch — go out over its process HTTP client, which carries no SSRF guard.
  - So a private (100.64) issuer or Graph host is dialled directly and boots fine when no daemon proxy is set.
  - Behind a corporate proxy the knobs are `WARDYN_DAEMON_PROXY_URL` and `WARDYN_DAEMON_NO_PROXY`, not process `HTTPS_PROXY`/`NO_PROXY`, which are never set on wardynd ([`docs/ENV.md`](ENV.md)).
  - List in `WARDYN_DAEMON_NO_PROXY` a private issuer or Graph host that wardynd can itself resolve and reach directly; leave it off the list when the corporate proxy is the only route to it.
  - A host the corporate proxy cannot reach and that is not on the list fails discovery at boot, and none of the site-config fields above can fix it.
  - For a split-horizon issuer (public URL, internal resolution) use `WARDYN_OIDC_INTERNAL_ISSUER`.

## AWS sign-in per person and starting runs

### AWS SSO per person

- A `bedrock_sso` model provider (Settings → Model providers) means **each person signs in to AWS themselves**, and their runs use their own session.
- Runs on a person's own runner: see [bedrock_sso on a laptop runner](operations/hybrid-laptops.md#bedrock_sso-on-a-laptop-runner); it needs proxy-inject on.
- There is no shared AWS session: since 0.8 the agent roster carries no model credential, and the upgrade converted a `per_user` or `shared` `bedrock_sso` roster row into such a provider (migration `0100_model_provider_conversion`; see the [CHANGELOG](../CHANGELOG.md)).
- **How somebody signs in.**
  - They open Getting Started (or the New Run screen) and choose the provider's sign-in.
  - By default `wardynd` runs the sign-in itself, with no sandbox ([below](#an-aws-sign-in-without-a-sandbox-wardyn_aws_signinserver)). The rest of this section is the sign-in sandbox that `WARDYN_AWS_SIGNIN=sandbox` keeps.
  - With `WARDYN_AWS_SIGNIN=sandbox`, Wardyn launches a throwaway container-login sandbox: default-deny egress pinned to the AWS SSO endpoints, a 30-minute idle cap, no workspace, no repo, no credential mounts, never recorded.
  - The sandbox prints a device code; they finish the sign-in in their own browser.
  - If they are not already signed in to the AWS portal, the portal's sign-in redirect drops the `?user_code=` and lands on the portal home. They open the verification link a second time.
  - The route (`POST /model-providers/{id}/sign-in`, no body) admits anyone who may launch an agent the provider serves and is granted the provider — admins included, each capturing their OWN session.
- **The sign-in run carries its own allow-list, and a governance profile's `denied_domains` still binds it.**
  - The sign-in sandbox's `allowed_domains` are its own: `*.awsapps.com` (the access portal) and the provider's region-scoped AWS SSO hosts (`oidc.<region>`, `portal.sso.<region>` and `device.sso.<region>` under `amazonaws.com`).
  - Any other host it dials is refused and raised as a pending approval for review (`deny_with_review`), not refused silently; once approved, a retry passes.
  - A governance profile's `allowed_domains` is not intersected into it, so narrowing a profile's `allowed_domains` does not lock the people under it out of signing in.
  - A profile's `denied_domains` is: the sign-in run is dispatched under the signing-in person's ceiling like any other run, the profile's denies are unioned into its policy (`run.ceiling.reassert` lists them under `denied_added`).
  - A deny beats an allow at the proxy.
  - So a `denied_domains` entry that names one of those SSO hosts, or a `*.` suffix that covers one, makes the sign-in fail at that host (`policy:denied`) for the people under that profile.
  - An operator, or a member with no profile assigned, has no denies to apply.
  - Take the SSO hosts out of the profile's `denied_domains` rather than widening `allowed_domains`.
- **Launch with a lapsed session.**
  - `POST /runs` refuses a run whose own session for the chosen provider is missing, or expired with no refresh token that could renew it, BEFORE any run exists (`422`, with `"reason":"model_credential"`).
  - Review's preflight and create renew an expired session whose refresh token still lives, the same way, so both give the same answer. The policy preview never does, nor does a run that waits in a pool's queue. A renewal AWS refuses refuses the run, naming AWS's answer, and opens the sign-in door.
  - Launch is never pre-checked on the console's cached status — the server is the gate.
- **What the sign-in sandbox is, and what it is not.**
  - It is the AWS CLI and nothing else: no LLM harness, no repo, no mounts.
  - Its run is labelled `harness login` server-side, and the run page names it, so opening it from `/runs` is not a mystery box.
  - Typing `claude` or `codex` in it answers *"This is the AWS sign-in sandbox, not a coding agent. Start a Claude Code run from New run."* and exits non-zero, rather than the `command not found` that reads like a broken run.
- **The sandbox signs itself in.**
  - ONE chained command does the whole capture — `aws sso login --sso-session wardyn --no-browser --use-device-code && wardyn-aws-sso` — and both halves matter: `aws sso login` alone leaves the session in `~/.aws/sso/cache`, where it dies with the container, and `wardyn-aws-sso` is what uploads it through the brokered endpoint.
  - Since 0.7.5 the IMAGE runs that command, not the console: `agent-run --idle` creates a `wardyn` tmux session on `signin-pane.sh` BEFORE its own workspace prep, the pane prints *"wardyn: sign-in running — AWS sign-in sandbox. Finish the device-code step in your browser. Nothing else runs here."*, waits up to five minutes for prep, and runs the pair at most ONCE.
  - Every attach path joins that one session — Wardyn's sign-in pane, `wardyn attach`, an SSH attach, and **the Runs list** — because attaching is `tmux new-session -A -s wardyn`, attach-or-create.
  - So the path that used to hand out a bare prompt now shows the sign-in already in progress.
  - If prep never finishes it runs nothing and prints *"wardyn: workspace preparation did not finish — stop this run and start a new sign-in."*
  - If the session could not be started at all (no `tmux` in a derived image), an attach lands on a plain shell that prints *"AWS sign-in sandbox — nothing else runs here. The sign-in did not start on its own; run: `<the chained command>`"*.
  - It runs once on purpose.
  - A retry would mint a SECOND live device code while the person may still be entering the first, and a refusal that is deterministic (a wrong-account pin) cannot be fixed by signing in again.
  - When the pair does not complete, the pane says so and names the command: *"wardyn: sign-in did not complete — start a new sign-in from Getting Started, or run: …"*.
  - When it does, it says *"wardyn: sign-in command finished — this pane is now a plain shell."* and hands the pane over as a shell, with the scrollback intact for somebody attaching late.
- **An unpinned multi-account sign-in asks a question in the pane.**
  - If the provider pins `sso_account_id` and `sso_role_name`, the sign-in is fully unattended once the browser step is done.
  - If it does NOT, and the person's SSO session reaches more than one account (or more than one role in the chosen account), the helper asks WHICH ONE.
  - It asks in the sign-in terminal.
  - It allows three tries.
  - Anyone with a WRITABLE attach can answer — the console's sign-in pane, `wardyn attach`, an SSH attach, or the Runs list when they hold the terminal.
  - A read-only viewer cannot; the prompt itself has no deadline, so it waits until a writable attach answers or the sandbox's own 30-minute idle cap ends the run.
  - Pin the account and the role on the provider and the question never comes up.
  - While the sandbox waits on the answer, the sign-in panel's own copy already narrates the sign-in as done (`CAPTURE_HANDOFF`).
  - The browser step finished.
  - So the person reads "click or tab into the terminal, type the number, press Enter" rather than a claim that Wardyn is still waiting on them externally.
- **Signing in from Getting Started is still the path to prefer** — it watches for the helper's success marker, corroborates the capture with the server, and shuts the sandbox down when it lands.
  - The Runs-list path shows the same sign-in; it just has no console around it — with one difference worth stating.
  - Nothing server-side stops a login run when the capture lands (the shutdown is the console pane's own kill), so a sandbox opened from `/runs` stays up until the reaper's 30-minute idle cap.
  - The run page says so.
- **Version skew (console newer than the image).**
  - The aws-sso image tag is version-locked on the ghcr default, but an operator `WARDYN_AGENT_IMAGES` pin — what a private-registry estate uses — can pair a 0.7.5 console with a pre-0.7.5 image that does not self-run.
  - The sign-in pane covers it.
  - It waits 12 seconds after attaching and, ONLY if the sandbox has not announced itself (no `wardyn: sign-in running`, no device URL, no success or refusal marker), types the chained command itself, exactly as 0.7.4 did.
  - The first thing the new image prints is that announcement, before its own prep wait, so on a current image the console never types and a second sign-in is never started over a running one.
  - If you pin agent images, pull the 0.7.6 aws-sso image at the same upgrade.
- **The launch answers before the sandbox is up.**
  - With `WARDYN_AWS_SIGNIN=sandbox`, `POST /model-providers/{id}/sign-in` returns `{run_id, state: "PENDING"}` as soon as the run row exists and the launch is stamped; the pane then polls the run and attaches once it is RUNNING.
  - The reason is that a **first start may need to pull the image**: that pull, plus (on Kubernetes) the network-policy canary, can exceed the console's own request deadline.
  - It is not specific to an upgrade.
  - A first install pulls too, and a host that already has the image pulls nothing — which is why the console's own waiting copy hedges the same way.
  - The synchronous version answered so late that the console reported the control plane unreachable over a launch that was working.
  - The console also dropped the run id, leaving a sandbox alive to its 30-minute idle cap with nothing able to name it.
  - Cancel now kills it from the first second.
  - A launch that fails AFTER that answer fails the RUN (a `FAILED` state and a `failure_hint` the pane renders), never a silent PENDING.
- **The access portal is the admin's, not theirs.**
  - The launch uses the provider's `sso_start_url`, region and pin; the sign-in route takes no body.
  - That is a security property, not a convenience.
  - The capture is bound to the portal the launch was seeded with, so a caller-chosen URL would let anyone bind their capture to an identity provider and account of their choosing.
- **Which AWS account and role a sign-in may capture — pin it.**
  - A person's SSO session commonly reaches more than one AWS account, and `ListAccounts` returns them in AWS's order, not yours.
  - Set `sso_account_id` and `sso_role_name` on the provider, beside `sso_start_url`: **the sign-in proposes, the provider disposes.**
  - Both together or neither.
  - The pin is enforced at every door, and each fails CLOSED:
    - **Sign-in** — the in-sandbox helper verifies the pin against the SSO portal and prints `wardyn: aws sso credential rejected: …` on the login terminal rather than uploading.
      - It never falls back to the first account.
    - **Capture** — the upload is bound to the provider's values AS THEY READ AT LAUNCH (stamped on the run's own `harness.login.start` row), and lands only while the provider is still the one it was launched for.
      - A blob that disagrees — or, on an unpinned launch, that names an account the provider's model ARN does not live in — is refused with 400.
      - And with it comes a `harness.credential.refuse` audit row carrying a `reason` from a fixed vocabulary ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).
      - Refused, never rewritten.
    - **Run** — `POST /runs` (422) and dispatch (the run goes FAILED, no sandbox, no credential authored) compare the stored session against the provider's CURRENT pin and refuse, naming both pairs, when they disagree.
      - Signing in again replaces the stored session.

> [!WARNING]
> **What an unpinned provider leaves open, stated plainly.**
> With no pin, the ROLE is whatever the sign-in chose — and so is the account, unless the provider's model is a full ARN, which constrains the account only.
> The pin is the fix; both halves of it.

- **How long the role credentials a run holds live — set it on the permission set.**
  - A `bedrock_sso` run and an AWS CLI component both get them from the portal's `GetRoleCredentials`, which takes no duration, so Wardyn cannot request a shorter session ([`internal/api/runs_dispatch_sso_inject.go#awsSSORoleCredentialsPath`](../internal/api/runs_dispatch_sso_inject.go)).
  - Their lifetime is the IAM Identity Center permission set's session duration. `PT1H`, the shortest AWS allows, bounds what a sandbox holds to one hour.
  - They stay valid at AWS after the run ends. Revoking the role's active sessions in IAM ends them early.
- **What the control plane holds.**
  - One age-encrypted blob per person per provider, in that person's own secret namespace under the provider's name.
  - It holds the SSO access token, its refresh token, the client registration, and the account/role the session mints role credentials for.
  - Reads never fall back: a person with no capture of their own resolves as *not signed in*, never as anyone else's session.
  - Wardyn renews the access token control-plane side at dispatch while the client registration lives (see "wardynd's own egress" above), so a one-hour token does not mean an hourly sign-in.
- **What it never holds.**
  - Anybody's AWS console password, their MFA, or their browser session.
  - A sign-in that Wardyn cannot renew surfaces as "sign in again", never as a run that silently borrows somebody else's credential.
- **The admin token is not a person.**
  - With OIDC configured, a sign-in attempted with the shared `WARDYN_ADMIN_TOKEN` bearer is refused (422): every capture made with it would land in one namespace and overwrite the last one.
  - A real console sign-in or a `wdn_` API token, which carries its owner's own identity, is the way in.
- **Blast radius.**
  - A compromised sandbox reaches THAT person's SSO session and the role credentials it mints, not the organisation's.
  - The `harness.credential.capture` and `harness.credential.refresh` audit rows carry `owner` (the capture also names `model_provider`), so "whose credential" is answerable from the trail, and `harness.credential.refuse` says which captures were turned away and why.
- **What ends a stored sign-in, and the audit row for each.**
  - The provider refusing its refresh token at a renewal removes it (`credential.expired.delete`, `reason` `invalid_grant`).
  - Expiry removes it in the daily sweep (`credential.expired.delete`, `reason` `expired`; the access token's expiry, eight hours when the capture carried no refresh token).
  - Erasing the person's credentials removes it (`credential.erase`).
  - A `credential.revoke` row ends none of these: it records the end of a run's own credentials (`scope` `run_credentials`) and leaves the person's sign-in as it was.
- **Revoking a session.**
  - A person removes their own with `DELETE /model-providers/{id}/credential`; a security admin erases a named person's credentials with `DELETE /people/{principal}/credentials`.
  - Revoking the session at the IdP ends it too.
  - IAM Identity Center is the system of record, so terminating their Identity Center session (or removing their assignment) stops the refresh token redeeming and their console reads *sign in again* — the offboarding step.
  - The session also dies with its OIDC client registration.

#### An AWS sign-in without a sandbox (`WARDYN_AWS_SIGNIN=server`)

- By default (`WARDYN_AWS_SIGNIN=server`, [ENV.md](ENV.md#wardyn_aws_signin)), an AWS sign-in for a `bedrock_sso` provider or an AWS CLI component starts no sandbox. `wardynd` requests the device code from AWS IAM Identity Center itself, the person approves it in their own browser, and AWS returns the session to `wardynd`, which stores it in that person's own secret namespace as the sandbox sign-in does. The default is `server`; `WARDYN_AWS_SIGNIN=sandbox` keeps the sign-in sandbox until 0.13.0. A Claude sign-in keeps its sandbox on either value.
- It is a device-code sign-in, as the sandbox sign-in is: whoever approves the code signs the session in, so a person approves only a code they started.
- Wardyn stores the person's AWS session (access token, refresh token and client registration) and renews it. At AWS that session can reach every account and role assigned to the person; the limit to one account and role is Wardyn's own: the provider's pin, or the pair the person chooses from the list AWS returns when the provider pins none. Wardyn cannot end the session at AWS, and role credentials already issued last up to 12 hours.
- `wardynd` itself must reach `oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com` on port 443, through `WARDYN_DAEMON_PROXY_URL` where one is set. Operator setup shows an `aws_signin_reach` row for each, with `via_proxy` (the probe goes through a proxy), `latency_ms` once the host answered and `in_use`; a region only disabled providers name is listed with `in_use: false` and is not checked; `GET /api/v1/setup/status?recheck=aws_signin` probes again, at most once per 10 seconds per host. Fix a failed row, or set `WARDYN_AWS_SIGNIN=sandbox`.
- The routes, `wardyn provider sign-in <id>` and `wardyn provider sign-in --component <id>` are in [sdk.md](sdk.md#an-aws-sign-in-run-by-wardynd). The audit rows are the sandbox sign-in's own (`harness.login.start`, `harness.credential.capture`, `harness.credential.refuse`), written by `wardynd` with a `sign_in_id` and no run ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)). A run held for a re-sign-in is released by the person's next server sign-in, as by a sandbox one.

#### How long an AWS sign-in lasts

A `bedrock_sso` sign-in lasts as long as IAM Identity Center's session for it. Wardyn renews the session's access token by itself, but it cannot extend the session. When that session ends, AWS refuses the renewal, the run asks its owner to sign in again, and the message says how long after sign-in it happened. When people sign in to Wardyn and to IAM Identity Center through the same identity provider, three settings outside Wardyn decide how often that happens:

1. **IAM Identity Center session duration.** IAM Identity Center console → Settings → Authentication → Session duration → User interactive sessions. The default is 8 hours; it can be 15 minutes to 90 days. A change applies to new sessions only.
2. **Your identity provider's session for the IAM Identity Center application.** If the identity provider sends a session end time in its SAML assertion (`SessionNotOnOrAfter`), the shorter of the two applies. A sign-in-frequency or conditional-access policy on that application can also end it. Give it the same policy as the Wardyn console's application, so one doesn't end before the other.
3. **The same people on both applications.** Assign the Wardyn console application and the IAM Identity Center application to the same groups, so anyone who can start a run can also renew its AWS session.

None of these changes what a role may do, only how long a sign-in lasts.

Wardyn does not turn its own sign-in into an IAM Identity Center token through a trusted token issuer. That AWS call is signed with AWS credentials, so Wardyn would have to hold a standing AWS credential of its own.

### One live sign-in sandbox per person

- Starting a sign-in closes that person's previous one.
- Wardyn kills the caller's other non-terminal sign-in runs for the same agent before it creates the new run, and the superseded run's `run.kill` audit row carries `reason = superseded_by_new_login` and `superseded_for = <the person>`.
- It is a normal, successful kill, so a `run.kill` with `outcome=failure` still means a teardown or revocation step failed and the run may not be contained.
- The key is the run's `created_by`, which is not always a distinguishable PERSON.
- On an install with no OIDC, the shared admin-token bearer and a local-mode caller's principal are one shared credential, so two humans using that credential supersede each other's sign-ins ([`docs/AUDIT-ACTIONS.md`](AUDIT-ACTIONS.md)'s `run.kill` row).
- Superseding keeps an old browser tab from winning: the sandbox runs `aws sso login` itself, so a sign-in nobody is watching still completes when the person approves it in an old tab.
- Its (legitimate) capture would land after the one they just made, and the console would report *"The sandbox reported a capture the server does not have"* for a sign-in that had, in fact, worked.

Consequences worth knowing:

- **Retrying is safe, including under a concurrency cap.**
  - The supersede runs before the new run is created, so a member whose governance profile allows one concurrent run is ordinarily not refused by their own abandoned sign-in.
  - The supersede is best-effort (a lookup error skips it, and a losing CAS race is abandoned after three tries), so a concurrency-limited member can rarely still meet the cap.
- **A closed sandbox's upload is refused.**
  - A killed sign-in run's credential upload is refused with `harness.credential.refuse` / `reason = run_killed`, even inside the five-minute grace a terminal run otherwise has for its own tail uploads.
  - Credential revocation alone is best-effort; this is the belt.
- **The old sandbox's teardown is detached from the launch request.**
  - The state change is still synchronous.
  - The launch POST claims the KILLED transition (and frees the concurrency slot it held) before it answers, so the superseded run already reads `KILLED` by the time the caller sees a response.
  - But the sandbox teardown, the run identity's revocation and the `run.kill` audit row now run on a goroutine detached from the request, up to about 30 seconds per superseded run.
  - On Kubernetes it waits for the pod to actually go away.
  - None of that holds the sign-in POST open: a client that gives up (a closed tab, a proxy timeout) has already gotten its answer either way.
  - Nothing is lost and nothing is stuck — start the sign-in again.
- **Two sign-ins started at once leave one.**
  - A double-click, or the console and a `wdn_` token driving the route for the same person, are serialized by a per-person lock (`lockLoginSupersede`) held across both supersede passes and the new run's insert.
  - So the second launch sees the first and ends the caller's older sign-in.
  - A lock not taken within about 5 seconds answers 503 and starts nothing; the person signs in again.
  - A pass is unserialized whenever the pool cannot spare two connections at that moment (see the `WARDYN_PG_DSN` row in [ENV.md](ENV.md)): on every call at `pool_max_conns=1`, and transiently on a busy larger pool.
  - Each such pass proceeds and writes an `auth.signin_unserialized` audit row ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md#auth)).
  - Unserialized, two launches racing across replicas with clock skew can leave both sandboxes alive, and the next sign-in clears it.
- **A sandbox superseded mid-upload does not win.**
  - A capture takes the same per-person lock as a launch and re-reads the run's state before it stores.
  - So a capture from a sandbox the person's next sign-in replaced is refused (`harness.credential.refuse` / `reason = run_killed`) instead of overwriting the newer session.
  - A capture that cannot get the lock within about 5 seconds is refused with `reason = signin_busy` and stores nothing.
  - Whoever is watching the old sandbox sees "This sign-in sandbox was closed — a newer sign-in for you replaced it…" and finishes in the new one.
  - At an unserialized pass (every call at `pool_max_conns=1`) there is no lock, so a supersede landing between the re-read and the write can still lose to the old capture; the next sign-in replaces it.

### What the sign-in pane's waiting messages mean

The pane polls the run while the sandbox comes up and says which of four states it is in:

| On screen | What Wardyn knows |
|---|---|
| "Starting the sign-in sandbox…" | Reads are healthy, OR have been failing for under 10 seconds (a blip); the sandbox is not up yet; less than a minute has passed since launch. |
| "Still starting — Wardyn can read the sign-in sandbox, it just isn't up yet…" | Reads are healthy, past a minute since launch, and the run carries no `status_detail` (a pre-0.7.6 daemon, or a Docker warm image with nothing to report). |
| | Nothing on this path can *prove* a pull is what it is waiting on, which is why the sentence is hedged. |
| the substrate's own reason (e.g. "Waiting for a machine with room for this sandbox.", "Downloading the image…") | Reads are healthy and the run's `status_detail` names a non-terminal reason ("[What a starting run is waiting on](#what-a-starting-run-is-waiting-on)", above). Since 0.7.6 this REPLACES the generic "Still starting" hedge; the clock budget is unchanged, only the sentence is more honest. |
| the substrate's own reason, Cancel only, no clock | `status_detail`'s reason is TERMINAL (`ImagePullBackOff`, `CrashLoopBackOff`, …) — the wait ends in seconds, not after five minutes, because trying again gets the same answer until the cluster or the image changes. |
| "Wardyn can't read the sign-in sandbox right now — still trying…" | The console's reads of the run have been failing for at least 10 seconds (a daemon restart, an ingress 5xx, a roster edit that made the read a 403). The sandbox itself may be perfectly fine. |
| "Wardyn stopped being able to read the sign-in sandbox…" | Reads have been failing for at least five minutes AND at least 15 consecutive polls. The wait ends; the run id is kept, so Cancel still tears the sandbox down. |

- The wait is graded on BOTH the clock and a poll-count floor, not on poll ticks alone.
- The clock (five minutes of failing reads) says the outage is real.
- The 15-failure floor — kept from the old tick budget — says it is not one hidden-tab poll pretending to be one.
- A backgrounded tab skips ticks entirely, so a single failed read after ten minutes away must not immediately read as unreadable.
- A healthy wait with no reason to report is never ended by the pane, however long the pull takes.
- A healthy wait carrying a TERMINAL reason ends on the reason instead — what otherwise bounds it is the server, below.

### What a starting run is waiting on

- A run sits in `STARTING` for the whole of `CreateSandbox`, and there is no sandbox reference until it returns, so the runner reports what the substrate is doing while it waits.
- Every poll of the proxy pod and of the agent pod computes one line and, when that line CHANGES, writes it to `agent_runs.status_detail`.
- The console renders it on the run header, on the Runs board row, in the run page's terminal pane while the run is Pending or Starting, and in the sign-in pane (below).

The line is the substrate's own words, in the shape `<component>: <Reason>[: <message>]`:

| line | what it means | does waiting fix it? |
|---|---|---|
| `agent: ContainerCreating` | the kubelet has the pod and is getting a container ready — which includes pulling the image | yes |
| `agent: PodInitializing` | as above, init containers | yes |
| `pod: Unschedulable: <scheduler's message>` | no node will take the pod (a taint, a full cluster, an unbound claim) — read the message | yes, if the cluster changes |
| `pod: Pending` | the pod exists and nothing has claimed it yet | yes |
| `image: Building` | the control plane is building this run's sandbox image (a wrapped base image, a devcontainer, a workspace image), up to 30 minutes. | yes, up to the 30-minute build bound |
| | Written only when a build actually starts, never on a cache hit, and carries no image or repo reference. Shown while the run is `PENDING` only | |
| `image: Pulling: <ref>` | the image is downloading now. Docker: the host does not have it. Kubernetes (since 0.8, #807): the kubelet's latest Event for the agent container, or for an init container of the same image, is `Pulling` | yes |
| `agent: ImagePullBackOff: <registry's message>` | the registry refused or the tag does not exist | **no** |
| `agent: ErrImagePull: <registry's message>` | as above, first failure | **no** |
| `agent: InvalidImageName: <message>` | the reference does not parse | **no** |
| `agent: CreateContainerError: <message>` | the image exists; the kubelet would not make a container from it | **no** |
| `agent: CreateContainerConfigError: <message>` | usually a missing Secret or ConfigMap key | **no** |
| `agent: CrashLoopBackOff: <message>` | the container starts and exits, repeatedly | **no** |

- The six "no" reasons are terminal.
- The sign-in pane ends its wait on them in seconds rather than after five minutes, and offers only Cancel, because trying again gets the same answer until somebody changes the cluster or the image.
- They are the list in [`internal/runner/waiting.go`](../internal/runner/waiting.go) (`TerminalWaitingReasons`), which the Kubernetes poll loops, the control plane's read projection and the console's mirror all read from.
- `image: Building` is the one line the control plane writes itself rather than a substrate reporting it.
- The build runs before dispatch, so the line is true only while the run is `PENDING`.
- The API shows it there, and blanks it on a `STARTING` run, where a warm Docker start never overwrites it and a finished build must not narrate the sandbox start.
- It is written outside the start-wait accounting, so a long build never appears in `wardyn_run_start_wait_seconds`.
- After a daemon restart the last stored line stays on the row.
- A run that was `PENDING` or `STARTING` has no `sandbox_ref` yet, and `finalizeUndispatchedRuns` reaps such a run only after `undispatchedGrace` (twice the 30-minute image-build bound, so about an hour after the restart).
- Until then a run whose build or start died with the daemon can still read `image: Building` (or the last substrate wait) as if it were current.
- It is not: kill the run and launch it again.
- `status_detail` is display-only, never interpreted, and never cleared by a write.
- The API blanks it at READ for any run that is not `STARTING` (for `image: Building`, any run that is not `PENDING`).
- The exception is a run that FAILED on one of the terminal reasons, where the reason IS the failure.
- The last reason therefore survives on the row for a `SELECT` postmortem without the console ever narrating a finished run's old wait.
- A run read from a pre-0.7.6 daemon, or a run that started before this upgrade, simply carries no reason.

### Fleet capacity

- `GET /api/v1/admin/runs/capacity` (admin or `security_admin`) returns what the fleet's runs were configured to reserve, summed from the values each run recorded at dispatch.
- The response says `basis: "configured_reservations"`: these are not measurements, and the endpoint never execs into a sandbox or calls the runner.
- One query reads the non-terminal rows.

| Row | Counted as holding |
|---|---|
| `STARTING`, `RUNNING`, `WAITING_FOR_CONFIRMATION` with no `lost_at` | yes, paused runs included (a paused sandbox keeps its pods) |
| unschedulable: `STARTING` with the reason `Unschedulable` | yes, and listed under `unschedulable` (at most 20, oldest first, with `unschedulable_total`) |
| kept after an outage, before its end (its agent still runs; only its proxy was stopped) | yes, its agent only (no proxy); also counted as `kept` |
| kept otherwise: after its end, a reboot, or an outage past its end (`lost_at` set, agent stopped) | no; counted as `kept` |
| bound to a registered runner, or placed outside this deployment (a local placement, or a runner that is not one of its own) | no; appears only in `states`, `kept` and `paused` |
| `PENDING` | no; appears only in `states` |
| `QUEUED` (waiting for a slot in a capped runner pool) | no; it holds no slot and no reservation, and appears only in `states` |
| terminal | no |

- Kubernetes rows sum requests and report limits beside them; Docker rows report caps, and a proxy with no CPU cap adds nothing to the CPU sum (`proxy_cpu_uncapped` counts them).
- `by_runner` keeps the two kinds apart, and `totals` carries the deployment's own kind.
- A holding row that recorded no reservation (a run from before it was recorded, a failed best-effort write, or a `STARTING` run between its create and the dispatch write) is counted in `unknown` and adds to no sum.
- `by_owner` lists the top 50 owners by held CPU, with `by_owner_truncated` when more exist.

> [!WARNING]
> Residual: a run whose teardown failed after it reached a terminal state is not counted, though its pods may still exist; `POST /admin/sandboxes/sweep` reaps those.

### A runner's run whose sandbox is gone

- A registered runner reports each run's sandbox when it connects, and while it stays connected the server checks each running run's sandbox every few seconds. When two of these reports, at least 30 seconds apart with none between that found it there, find a `RUNNING` run's sandbox gone with no exit code (its container removed, its pod lost, its macOS VM stopped or the Mac restarted), the run is ended `FAILED`, lost with reason `gone`. Its slot frees at once, and a runner held back on connecting comes back online.
- With several server replicas, only the one holding the runner's connection can check its runs, so a run there may take a few minutes longer to end.
- A runner with macOS VMs turned off reports its macOS VM runs as unknown, not gone, both on connecting and to the server's checks, and they are not ended. Reviving one lost to an outage answers `revive_agent_status_unreadable` until macOS VMs are back on.

> [!WARNING]
> Accepted: a runner started against a different Docker daemon than the one holding its sandboxes (another `DOCKER_HOST`) finds every sandbox gone, and its running runs end `FAILED`. No setting turns this off.

### Docker host: run networks

- Docker sandboxes need Docker Engine 28.0.0 or later. By default each run's network then has no address on the Docker host, so the agent reaches its proxy and nothing on the host.
- An older engine refuses every run, unless `WARDYN_ALLOW_HOST_REACHABLE_RUN_NETWORK=1` is set on `wardynd` or `wardyn-runnerd`. It is off by default.
- On Engine 28 or later Wardyn requests an isolated network with IPv6 off. It checks the network after creation and again on restart or proxy replacement. By default an incompatible network is refused. With the override enabled, Wardyn warns and can use it.
- A network keeps the shape it was created with. With the setting off, a run started before the upgrade is refused a restart or a revive; start a new run instead.
- A daemon whose `default-network-opts` turn IPv6 on for bridge networks refuses runs by default. With the override on, Wardyn warns instead.

### Docker host: one subnet per run

- Every Docker sandbox gets its own internal network, and each network holds one subnet from the daemon's `default-address-pools`.
- The daemon's defaults hold about 30 networks, shared with `docker0`, the Wardyn control-plane network and every compose stack on the host.
- So a host with the default `daemon.json` starts failing new sandboxes near 28 concurrent runs.
- `WARDYN_MAX_CONCURRENT_RUNS` defaults to unlimited, so nothing in Wardyn stops a run before the daemon does.
- A create that finds no subnet fails with a sentence naming this remedy, then the daemon's own error.

| Setting in `/etc/docker/daemon.json` | Networks it holds |
|---|---|
| none (the daemon's defaults) | about 30 |
| `"default-address-pools": [{"base": "10.200.0.0/16", "size": 28}]` | 4096 |

1. Pick a base range the host does not route anywhere else (not a corporate or VPN range).
2. Add the `default-address-pools` line to `daemon.json` and restart the daemon; networks that already exist keep their subnets.
3. Optionally set `WARDYN_MAX_CONCURRENT_RUNS` below what the pool holds.

Or leave `daemon.json` alone and give Wardyn its own range:

- Set `WARDYN_DOCKER_RUN_SUBNET_POOL` on `wardynd` or `wardyn-runnerd` to a range no host route or VPN uses (for example `10.200.0.0/16`); Docker checks only its own networks.
- Each run network then takes the next free `/28` of it (`WARDYN_DOCKER_RUN_SUBNET_SIZE` changes the length).
- Free means no network on the daemon overlaps it, so a restart, a second replica and other stacks all count.
- A full range refuses the run with a sentence naming the setting.
- The orphan sweep removes the network of a run that is gone, which hands its subnet back. It does so with or without this range.

### The start deadlines

The pane waits; the runner does not. These are the bounds you size:

| Setting | Default | Bounds |
|---|---|---|
| `WARDYN_SANDBOX_START_TIMEOUT` | 3 minutes | The whole sandbox start, across both pods |
| `WARDYN_SANDBOX_CAPACITY_WAIT` | 15 minutes | A pod the scheduler cannot place for lack of room |
| Boot egress canary (`canaryWaitTimeout`, [`internal/runner/k8s/canary.go`](../internal/runner/k8s/canary.go)) | 3 minutes a phase, fixed | The canary; neither setting moves it |

- **The start timeout** is one absolute deadline, counted from the moment the proxy pod is created.
  - It covers the proxy's scheduling, image pull, config-staging init container and Ready, then the agent's pull and Running.
  - It is not restarted when the agent pod is created, and a change in the reason a pod is stuck never resets it.
  - A first pull of the `aws-sso` image was measured at 131 seconds on one estate; raise the timeout for a slower registry.
- **The capacity wait** covers `Unschedulable` pods (for example `Insufficient cpu`).
  - The run stays `STARTING` with "Waiting for a machine with room for this sandbox." and the poll backs off to every few seconds.
  - That time is counted apart from the start timeout, so a run that waited ten minutes for room still has its full start budget to pull an image.
  - The longest a run can sit in `STARTING` is the two added together: 18 minutes by default.
  - `0` turns the wait off: an unplaceable run fails at the start timeout.
- **Terminal states never wait.** `ImagePullBackOff`, `CrashLoopBackOff`, a failed init and the like fail the run at once, inside a capacity wait as anywhere else.
- **The canary's two phases** must fit inside the chart's 450 second startup probe.
- While the sandbox create blocks, wardynd holds the run's watcher lease with a heartbeat, so another replica's sweep does not adopt a run that is still being set up.
- `GET /api/v1/setup/status` reports both values (`runner.sandbox_start`, Kubernetes only) and the checklist shows them as the `sandbox_start` row. The console's "taking longer than expected" bound for a starting run is the two added together plus 90 seconds, read from there.
- A pull slower than the start timeout fails the run: it carries a `failure_hint` naming the deadline and the pod's Pending state, and the pane shows that sentence rather than a guess.

**A first pull after an upgrade is not a fault.**

- Every image tag changes at a version bump, so the first start on each node after an upgrade re-pulls. That is a two-minute wait.
- The Docker substrate asserts a download outright, because `ensureImage` has just checked and the host does not have the image.
- Kubernetes does too while the kubelet's `Pulling` Event is the latest thing it has said about the agent container, or about an init container of the same image, which runs first.
- Without that Event, or with the Events read refused, all Wardyn has is `ContainerCreating` or `PodInitializing`, which the kubelet reports for a pull and for everything else it does before a container runs. The console then says a first start can take a couple of minutes while the image downloads.
- To avoid the wait, get the agent and `aws-sso` images onto every node at upgrade time: a DaemonSet that pulls the new tags, or the node cache of the cluster's registry mirror.

**The chart change that reads the `Pulling` Event.**

- Every other reason comes from `pods: get`, which the chart already grants. `Pulling` lives only in the pod's Events, so the namespaced k8s-runner Role grants `events: list`: `list` only (no `get`, no `watch`), never in the ClusterRole. `make helm-lint` fails a render that widens either.
- The runner lists at most once a second, only while the agent container is `ContainerCreating` or `PodInitializing`, field-selected on the pod's kind, name and UID.
- Under `k8s.allowRunsInReleaseNamespace=true` that verb reads every co-tenant workload's Events in that namespace, because a `fieldSelector` is a client convenience that RBAC cannot enforce. That sits inside the namespace blast radius the render-time fail in [`deploy/helm/wardyn/templates/rbac.yaml`](../deploy/helm/wardyn/templates/rbac.yaml) already names for that setting (exec into and delete any pod there, create or delete any Secret there).
- Nothing an Event says is surfaced: the image ref comes from the pod spec, and the Event only chooses between two sentences Wardyn wrote.
- If you write the Role yourself (`k8s.rbac.create=false`), add `events: list`. Without it the read fails closed: it is switched off for the rest of that start, the create goes on, and a pull reads as `agent: ContainerCreating` or `agent: PodInitializing`.

### Telling an estate-side failure from a Wardyn one

- If people report *"Wardyn stopped being able to read the sign-in sandbox"*, the reads were failing.
- The cause is almost always in front of Wardyn.
- Examples: an ingress/WAF 5xx or 429 against a 2-second poll, or a `wardynd` pod rolling during the upgrade that triggered the pull.
- Run both of these while it is happening — one shows what the console's poll sees, the other what the sandbox is actually doing:

```sh
# What the pane's poll sees. Same route, same cadence. Watch the status codes.
while :; do
  curl -s -o /dev/null -w '%{http_code} %{time_total}s\n' \
    -H "Cookie: $WARDYN_SESSION" "$WARDYN_URL/api/v1/runs/$RUN_ID"
  sleep 2
done

# What the sandbox is doing, on the cluster side.
kubectl -n "$WARDYN_NS" get pods -l wardyn.run-id="$RUN_ID" -w
kubectl -n "$WARDYN_NS" describe pod -l wardyn.run-id="$RUN_ID" | sed -n '/Events/,$p'
```

- A steady stream of `200`s with a Pending pod is a slow pull (pre-pull, above).
- A stream of `502`/`503`/ `429`, or `200`s that take tens of seconds, is the ingress or the daemon — no console change fixes that.
- `describe pod` is also where `ImagePullBackOff`/`ErrImagePull` shows up, which the runner treats as terminal and reports on the run.

### Testing AWS SSO without an AWS tenant

- Everything above is unfalsifiable without an AWS tenant — which is why, before 0.7.4, "a member signs in and their run gets THEIR OWN credentials" was tested nowhere.
- It is testable now, on a throwaway kind cluster, with no AWS account and no real credential anywhere in the loop.
- **The cluster.**
  - `make agent-images` (the overlay loads this tree's `wardyn/agent-aws-sso:local` login image and refuses to start without it), then `WARDYN_QUICKSTART_HTTP_PORT=8280 WARDYN_QUICKSTART_SSH_PORT=2322 make kind-quickstart`, then `make kind-sso` (see [`deploy/kind/sso/README.md`](../deploy/kind/sso/README.md)).
  - The overlay adds Dex with one static principal per role path: `admin@wardyn.local`, `member@wardyn.local` and four more, password `password`.
  - It also adds `wardyn-awsssofake`: an unsigned fake of both AWS IAM Identity Center services (`sso-oidc` and the `sso` portal) on one in-cluster Service.
  - A bedrock-runtime stub runs on a second (`wardyn-awsssofake-bedrock`, port 8091).
  - So a model call takes the SigV4 passthrough real Bedrock gets rather than the portal's terminated tunnel.
  - `make kind-sso-down` removes the overlay; the cluster itself belongs to `make kind-down`.
- **The knobs.**
  - `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE=<url>` re-points both SSO services at that Service, moving five things together.
  - They are the containerized login sandbox's `AWS_ENDPOINT_URL_SSO`/`_SSO_OIDC`, the captured-credential sandbox's same pair, the SSO egress allow-list entries, the login flow's own `device.sso.<region>` entry, and the dispatch-time `CreateToken` URL.
  - It is **refused unless `WARDYN_ALLOW_TEST_ENDPOINTS=true`** is also set, and every boot carrying it logs a warning opening `TEST HATCH ACTIVE`.
  - Unset — every real deployment — nothing changes.
  - It is not a Bedrock provider's `bedrock.base_url` (a different service, and a supported production posture), and it is not the global `AWS_ENDPOINT_URL`.

> [!WARNING]
> Read [THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) residual #45 before setting either var anywhere that holds a real credential.
> An operator who sets both has pointed a real sign-in at a server that can hand back credentials of its choosing, and Wardyn cannot tell that server from AWS.

- The same acknowledgement unlocks one more thing: a plain `http://` `bedrock.base_url` on a model provider.
- This is the SigV4 passthrough lane of a `bedrock_sso` provider.
- No per-run TLS-MITM terminates for it.
- So without the acknowledgement the provider save is refused on rule 1 (`must be https://`) before the SSO hatch is even reached.
- That relaxation is rule 1 and nothing else.
- An embedded credential, an empty host, a metadata literal, the public host itself, a query or a fragment all still refuse the save exactly as they do in production.
- The walk itself no longer needs it: it serves the fake over HTTPS under a throwaway CA it mints each run and installs as the chart's `trustedCA`.
- So wardynd, every run's proxy and every sandbox trust the fake the way they would trust a corporate CA.
- **Reaching the fake from a sandbox — the step that fails first if you skip it.**
  - The fake is addressed by its **Service** name, never a pod IP, and site-config `internal_hosts` must lift it **before the first sign-in**.
  - The sandbox's egress goes through the proxy sidecar, which denies any host resolving to a private address unless an `internal_hosts` rule lifts it — and the lift refuses the proxy's own interface subnets.
  - A pod IP is on the pod CIDR, which IS that subnet, so a pod IP can never be lifted however it is declared; a ClusterIP is on the Service CIDR, which can.
  - The throwaway walk scopes the rule to the Service CIDR your cluster actually uses; on a cluster you keep, scope it to the fake's ClusterIP as a `/32`.
  - Read it off the apiserver's `--service-cluster-ip-range`, do not assume `10.96.0.0/16`.
  - [`scripts/kind-sso-walk.sh`](../scripts/kind-sso-walk.sh) reads it off the apiserver itself.
  - A set `WARDYN_KIND_SSO_SERVICE_CIDR` wins over that read, which is also how you rescue a failed one.
  - The same entry covers the Bedrock stub, because it is the same Service.
- **The walk.**
  - `WARDYN_TEST_K8S=1 scripts/kind-sso-walk.sh` does all of the above and then drives [`ui/e2e/walk/sso-member.spec.ts`](../ui/e2e/walk/sso-member.spec.ts).

> [!WARNING]
> **It resets the cluster first**: it restarts the quickstart's Postgres, which has no volume, so every run, workspace, secret and captured session on that cluster is gone.
> This is a throwaway cluster by design, never one you keep state on.

- Then both principals sign in through Dex, the admin declares the `per_user` lane and pins the account/role, the member completes the containerized `aws sso login` from their own seat.
- `/setup/status` reads the walk provider's `provider_access` row `live` for the member and `not_configured` for the admin at the same moment.
- The closing assertion is the one that is not Wardyn asserting about itself: the fake's own `/_seen` reports which account and role real botocore asked it to mint, and that the Bedrock stub was hit.
- **What the second spec adds (0.7.5).**
  - The walk now runs TWO spec files in one invocation and against one cluster — `./scripts/run-ui-e2e.sh sso-member sso-member-recovery` — in that order, because the second inherits the state the first leaves.
    - It is a member who is already signed in, and a roster pin that already contradicts nothing.
  - It covers the paths a member who is already `live` cannot reach from their own seat, and three things 0.7.4's walk did not touch at all:
    - **the org standard set in the CONSOLE, not by an API PUT.**
      - An admin drives the Agents tab once: mechanism, per-person credential source, and the three org settings the row carries (SSO start URL, pinned account, pinned role).
      - The walk then proves a MEMBER is bound by all of it.
      - New Run offers only the enabled agent, and the member's own sign-in pane has no start-URL field at all, because the organization's portal wins.
      - That last one is the proof an org setting is ENFORCED on a member rather than merely saved.
    - **the sign-in sandbox signing itself in, reached from the RUNS LIST.**
      - The member presses the CTA and immediately leaves the console.
      - Opening the run from `/runs` joins the same tmux session the image already started, shows the sandbox's own banner and the device-code URL, and the capture completes with the test typing nothing at all.
      - The absence of a keystroke is the assertion: before 0.7.5 the console typed the command and a Runs-list attach got a bare prompt.
    - **cancel, retry and supersede.**
      - A sign-in cancelled while it is still starting leaves no stored credential.
      - The retry replaces the blob (proven by the stored capture's `source_run_id` MOVING to the second run — "it reaches live" proves nothing about a member who was already live).
      - Starting a third sign-in over an abandoned one kills the orphan.
      - The ordinary case leaves exactly one live sandbox per person.
      - A rare timestamp race across replicas can leave two (see "[One live sign-in sandbox per person](#one-live-sign-in-sandbox-per-person)" below).
- It also holds a sign-in in `STARTING` for 65 seconds on purpose — by tainting the kind node so nothing the run needs can schedule.
- It then asserts that the console says the start is SLOW, and never that Wardyn cannot read the sandbox, with the pane's own 2-second poll answering 200 throughout.
- That is the live twin of the Go characterization test, and it is the datum that tells an operator whether an "unreadable" they saw was estate-side.
- The 65 seconds are not arbitrary and neither is what they hold up.
- On the server's cluster a sandbox creates its proxy and agent pods together, and the proxy's wait reports first, so under a taint the console reads the proxy pod as `Pending`.
- Since 0.8.6 an unschedulable pod waits under `WARDYN_SANDBOX_CAPACITY_WAIT` instead of failing at 90 seconds, so the run survives the hold.
- The hold is five seconds past the 60 at which the slow-start sentence appears, and the taint comes off the moment the assertion is made.
- A walk that is killed mid-case would leave the node unschedulable, so the walk script clears that taint before its own restarts and again on exit.
- **Run it on images built from the tip you are judging.**
  - The console is baked into the daemon image.
  - So a cluster loaded before a console change judges the OLD screens with the NEW assertions — which is exactly how one 0.7.4 walk went red with a correct tree.
  - `WARDYN_KIND_SSO_REBUILD=1 WARDYN_TEST_K8S=1 scripts/kind-sso-walk.sh` rebuilds all five images the walk judges (`wardynd`, `wardyn-proxy`, `agent-aws-sso`, `agent-claude-code`, the SSO fake) from the working tree and reloads them first.
  - It retags the two `:local` agent images on that Docker daemon — a compose stack sharing that daemon adopts them for new runs, which the walk warns about once.
  - Either way the walk writes an `images.txt` into its evidence directory naming the tree's HEAD and each image's content digest and build time.
  - Since 0.7.6 it also writes a `MANIFEST.json` with the host and node digests compared per image, the dirty paths, the fake's TTL knobs and the kill-switch posture read back off the Deployment.
  - So "which tip did this prove?" is answerable afterwards rather than remembered.

> [!NOTE]
> **It is still a manual proof, not a CI job** — no workflow runs it, so a green result is evidence only for the tip somebody actually ran it on.

**And here is what a green walk still does NOT prove.**
Naming these is the point of the walk, not a caveat on it:

- **No real AWS tenant.**
  - Every SSO and Bedrock endpoint is an unsigned fake on the cluster.
  - It confirms which account and role real botocore asked it to mint.
  - It cannot confirm that AWS would have minted them, that the role's policy permits Bedrock, or that a real IAM Identity Center behaves as this fake does at any edge.
  - The real-tenant walk is a separate, owner-gated exercise.
- **No genuinely cold image pull.**
  - Images reach the node by `kind load` and the sandbox pod's pull policy is `IfNotPresent`, so nothing is ever fetched from a registry on any walk.
  - The hold above is manufactured with a node taint, which reproduces a pod that cannot SCHEDULE — not the network conditions of a slow registry, and not an `ImagePullBackOff`, which is terminal rather than slow.
  - What it does prove is the half an operator actually asked about: that a start which is merely slow is narrated as slow and never as unreadable.
- **The device-code URL is a bare path.**
  - The on-cluster fake is served by a handler with no public base URL of its own, so it answers `/verify?user_code=…` and the sandbox prints that.
  - Nothing here exercises a real portal's absolute URL, or a human opening one.
- **No real IdP.**
  - Dex with two static passwords stands in for the estate's Entra tenant, so group-to-role mapping, conditional access and token lifetimes are all out of scope here.
- **One person at a time.**
  - Both principals are driven serially by one browser; nothing here exercises two members signing in at once, or a member signing in while another's run is dispatching.
- **The device-code step is pre-approved.**
  - The fake approves every device code permanently, so the walk never exercises a human being slow, a code expiring before anyone attaches, or a browser leg that fails.

### Where people are told about model access

- Each person's connection to each model provider they may run on is the `provider_access` list in `GET /setup/status`: the provider id, a state (`live`, `expiring`, `expired_signin`, `not_configured` or `not_applicable`), a composed action sentence and, when the state names one, a deadline.
- A caller that is not a person, such as the shared admin token, reads `not_applicable` with no action.
- The console reads it once per session and then every five minutes (a hidden tab skips its ticks and a returning one refreshes at once).
- A strip above every User-view screen speaks per provider, in two cases:
  - the default provider of an agent the person may run, while their credential for it is `not_configured`, `expired_signin` or `expiring`;
  - any provider where they hold a credential that is `expiring` or no longer works.
- A Claude sign-in that is only `expiring` is left to Getting started.
- The strip carries the way back in: the provider's own sign-in or typed-key door, in a dialog on whatever screen they were on.
- Only the first-run line (`not_configured`) has a "Not now", which hides that provider's line for that person in that browser session. A lapse cannot be dismissed.
- The Admin view shows no strip, because a credential is a person's own and belongs to the User view.

### A run refused for a model credential

- When the model provider a run chose has no usable credential for its owner, the run is refused with the server's own sentence: a `422` at create, or a failed run if the credential died before dispatch.
- Both carry `reason: model_credential` with the `provider` and its `kind`, and only for a credential refusal; a provider that is off or unset gets no sign-in door.
- The dispatch refusal's `run.create` failure row carries the same three fields.
- The console grades that ending `credential` and renders the sentence with the provider's door beside it, in a dialog, on the run page.
- The button is offered only to the person who created the run, in the User view, and only while they still have a door for that provider.
- Anyone else, and every run in the Admin view, reads whose credential it was and gets no button, because a sign-in lands in the signer's own namespace and can serve nobody else's run.
- The admin's own run carries **Open in user view** in its place.
- Signing in from there does not restart anything.
- The run stays FAILED; relaunch is the run header's "Start a run like this one".
- The refusal sentences name a door the reader can open: Getting started or the model-access strip.
- The CLI prints the same sentence.

### A run is holding for a sign-in

- A run on the captured-AWS-SSO Bedrock lane can have its credential lapse **while it is working**.
- The proxy **parks** the sandbox's next credential exchange while the credential's owner signs in again.

**Renewal comes first.**

- The AWS SSO renewer runs every minute on the sweeper leader and renews a live run's session inside `WARDYN_AWS_SSO_REFRESH_SKEW` of its expiry, while the token in hand still works.
- The proxy's own resolve renews too, but only when the sandbox asks; the renewer covers a run that is quiet through the window.
- So the hold is for a session that could not be renewed: its refresh token was refused or is gone, or AWS failed until it expired.
- A refused refresh token is remembered in `aws_sso_refused_tokens` (migration `0194_aws_sso_refused_tokens`), so every replica grades it alike until a sign-in or a renewal replaces it.
- Each renewal writes one `harness.credential.refresh` row; the renewer's carry `trigger: renewer`, and Review's carry `trigger: preflight`. The renewer's passes are the `aws_sso_renewal` sweep in [sweep health](operations/monitoring.md#substrate-and-sweep-health).
- It skips a paused, lost or revoked run; the proxy's own resolve still renews for any run it serves.

**What the operator sees.**

- The run stays RUNNING.
  - Its header chip reads *Waiting for your AWS sign-in* (plus a count when something else is pending too).
  - The cockpit's approvals strip carries one row, *AWS sign-in needed*, whose single button opens the sign-in dialog.
  - There is no Approve and no Deny.
  - The request is answered by signing in, and the API refuses a decision on it with `409` — to the security tier and to the run's own owner or an admin.
  - A caller who does not own the run gets the same `404 approval not found` every other kind gives them, byte for byte, so the refusal cannot be used to ask whether a UUID is somebody else's sign-in request.
- The audit trail carries `credential.reauth.request` at the raise, with `owner`, `credential_source` and a `reason` from a closed set:
    - `spent`: the refresh token is gone at AWS;
    - `unavailable`: renewal failed transiently with nothing left to serve;
    - `not_found`: there is no stored session for that namespace.
  - It carries `credential.reauth.resolve` when a sign-in answers it, naming `resolved_by` and the `capture_run_id` it landed from.
- `/metrics` carries `wardyn_credential_reauth_total{outcome=requested|resolved|expired|cancelled|timeout}` and `wardyn_credential_reauth_wait_seconds` (sum/count — the average time a request stayed open).
  - **Each label is counted at its own transition**.
  - `requested` counts at the raise, `resolved` at the sign-in that answered it, `expired` where the 24 h sweeper ages a row out.
  - `cancelled` counts where a terminal run cancels one, `timeout` where the daemon ingests the sidecar's `credential:reauth-timeout` decision.
  - That decision row is written for a spent BUDGET and nothing else.
  - Some holds are ended by a proxy shutdown, by a killed run (which leaves its own `approval.cancel` row) or by a request answered with anything but an approval.
  - They refuse the sandbox with the same modelled 401 but are neither counted nor logged as a timeout.
  - So `timeout` always means "the owner had the whole window".
- **`timeout` is the label to alert on**, and the one to tune `WARDYN_CREDENTIAL_REAUTH_TIMEOUT` against: it means a sandbox's model call was FAILED because nobody signed in inside the budget.
  - A rising `timeout` beside a `wait_seconds` average near the budget says people are only just making it — lengthen the budget, or make the request more visible.
  - `wait_seconds` samples only the requests a sign-in answered; a request that timed out adds nothing to it.
  - So a rising `timeout` with a LOW `wait_seconds` average can mean the agent's SDK gives up before the hold does, and a few prompt sign-ins beside many unanswered requests look the same.
  - Bring the knob DOWN below that SDK's own patience, so the call fails fast instead of late, only once the agent's own log shows its model call timing out first.
- A series that is mostly `expired` is a deployment whose people never see the request at all — check that the console is reachable and that the roster names real principals.
  - Mostly `cancelled` means the runs are ending (killed, or finishing) before anyone answers.
- **A hold expiry is deliberately NOT counted on `wardyn_egress_denies_total`.**
  - Policy allowed the host and allowed the request; what ran out was a person's time, and that series is the one whose HELP promises "denial by policy" and which operators page on.

**What the operator can change.**

- `WARDYN_CREDENTIAL_REAUTH_TIMEOUT` (proxy sidecar, default `600s`, clamped `[10s, 1800s]`) is how long ONE hold waits.
- `WARDYN_AWS_SSO_REFRESH_SKEW`, `_SERVE_FLOOR`, `_RETRY_DELAY` and `_TIMEOUT` (wardynd) tune the renewal; see [docs/ENV.md](ENV.md#wardyn_aws_sso_refresh_skew).
- Lower it if your agent's SDK gives up before the hold does — on expiry the call fails with the AWS `UnauthorizedException` it would have got anyway.
- Both container runners forward it from wardynd's environment into every proxy sidecar, and the compose stack forwards it from the operator's shell into wardynd.
- A docker-gated measurement against the reference agent's own SDK (`wardyn/agent-claude-code`) found it still waiting on a parked credential exchange at eleven minutes — the test's own ceiling, not the SDK's.
- It was waiting, having made 28 `GetRoleCredentials` calls in that window, roughly every 30 s.
- So the 600 s default is the binding constraint, not that SDK; a less patient SDK is what the "lower it" advice above is for.

**The PENDING row outlives the hold, deliberately.**

- When the budget ends, the model call fails and the row stays PENDING — the sign-in is still wanted, and the next run needs it too.
- So a PENDING `credential_reauth` row is evidence that a sign-in was **asked for**; it is not evidence that a request is still parked.
- The 24-hour approval sweeper (`WARDYN_APPROVAL_EXPIRY_AFTER`) or the run's own terminal cascade closes it.
- Read the pair of audit rows, or the `credential:reauth-timeout` decision row, to tell the three apart.

**Bounds.**

- One hold per REQUEST, however many of the sandbox's concurrent calls discover the lapse.
- The hold belongs to the request rather than to whichever call opened it.
- So a client that gives up does not end it and a client that arrives later joins it instead of starting a second one.
- At most eight such workflows per run, after which the run is refused rather than asked again.
- A hold ends within one poll of a 401/403/410 on the approval read (which is what a killed run answers before its CANCELLED row is readable).
- It also ends after three consecutive 404s, and at its budget.
- It never ends later.

### Removed in 0.10.0

- `WARDYN_AWS_SSO_PROXY_INJECT=off` is gone: `wardynd` refuses to start on `off`, `false` or `0` (`refuseAWSSSOProxyInjectOff` in [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)), whether it comes from the environment, the `-aws-sso-proxy-inject` flag or the Helm value `awsSSOProxyInject`. To start again, unset it or set it to `on`. The default `on` applies to new dispatches only: a run already running keeps the lane it was authored with, a held run included.
- The AWS sign-in token now always stays at the proxy, and the sandbox's token cache holds a placeholder.
- `off` was the stopgap for a TLS-intercepting corporate proxy. Stage that proxy's CA instead:
  1. Put the proxy's root CA in a PEM bundle.
  2. Point `WARDYN_TRUSTED_CA_FILE` at it (see [ENV.md](ENV.md#wardyn_trusted_ca_file)).
  3. Start new runs. The `wardyn-proxy` then trusts that CA when it re-originates the sign-in lane.
- A proxy that cannot reach the AWS hosts is a routing problem, not a TLS one: use `upstream_proxy_no_proxy` and `internal_hosts` ("[Upstream proxy: the bypass list](#upstream-proxy-the-bypass-list-upstream_proxy_no_proxy)").

## Model providers: changes, the internal gateway and a local server

### A provider change removes people's credentials

<!-- Provider connection causes: itemised retention and disclosure rules; no additional prose budget. -->
- Changing a provider’s address, header scheme, extra headers or kind removes each person’s credential; nothing silently follows the new destination.
- Affected people see the reason and new destination host in Your model connections and launch recovery, then review it before connecting again.
- The owner-scoped change record contains only owner, provider ID and UID, reason, time and the already-disclosed destination host.
  - It contains no secret, encrypted copy, hash or secret-store reference.
  - Reconnecting clears it in the credential-write transaction; deleting the provider removes it.
  - Recreating the same provider ID with a new UID inherits neither credentials nor connection history.
- “Could not check” means the credential store could not be read: wait, then re-check; the credential may still exist.
- Older clients retain the neutral unavailable wording because cause fields are optional.
- Migration `0143_provider_connection_changes` creates an empty history table; pre-upgrade removals have no recorded cause.

### Internal model gateway

- Point a provider's model calls at an internal endpoint instead of `api.anthropic.com`/`api.openai.com`. [Model gateways and detectors](operations/model-gateways.md) has the LiteLLM, Portkey and OpenRouter recipes.
- An Anthropic or OpenAI provider's `base_url` (Settings → Model providers) re-points the proxy's brokered `/wardyn/llm/anthropic` / `/wardyn/llm/openai` route at the gateway, and a `custom_endpoint` provider is addressed by `base_url` alone. Its `fast_model` sets the haiku alias.
- A provider can list the models it serves (`models`); a run picks one, and the proxy refuses other model names on that provider's address. See [Models a provider lists](operations/model-gateways.md#models-a-provider-lists).
- Codex CLI on a `custom_endpoint` or `local_model` provider calls `<base_url><path>/responses`, the OpenAI Responses API, so the endpoint must serve it.
  - Set the Model field of the harness entry (it is per harness entry; the console hint is in [`model-providers-copy.ts`](../ui/src/app/lib/model-providers-copy.ts)) to a name the endpoint accepts.
  - From 0.10.0-rc.15, Codex CLI uses that Model on `custom_endpoint` too.

> [!WARNING]
> A Claude subscription provider's `base_url` re-points the sign-in token too.
> Every person who connects to it has their own Claude OAuth token sent to that gateway on every model call, so setting it is a trust decision for the people connecting.

- The address is validated when the provider is saved (`https://` only, RFC1918/CGNAT literal allowed, loopback/link-local/metadata/multicast/NAT64 refused, must not equal the public host) and forwarded to the proxy sidecar per run.
- No `SiteConfig.InternalHosts` declaration is needed for the gateway itself **on that brokered route**.
- Only the proxy's own `/wardyn/llm/*` handler resolves and dials it, per request, with its own refusal for the same disallowed address kinds (`Proxy.vetTrustedHost`, reached only via `Proxy.gatewayTarget`).
- That relaxed vet is scoped to the brokered route alone.
- A sandbox naming the gateway host on an ordinary CONNECT/plain-HTTP request is treated like any other host.
- Policy (`allowed_domains`) plus the unconditional private-IP guard apply unchanged.
- So a private-address gateway named by hostname stays unreachable that way without its own `SiteConfig.InternalHosts` declaration.
- Prefer a hostname gateway: one configured by IP literal must be listed by that literal in `allowed_domains`, and an exact literal-IP allowlist entry is honoured before the private-IP guard (`Policy.AllowsLiteralIP`).
- The gateway box then becomes reachable from the sandbox on every port over a plain CONNECT (no credential rides that path; injection happens only on the brokered route, [`path_prefixes`](operations/model-gateways.md#more-paths-on-the-same-host) and [`alias_hosts`](operations/model-gateways.md#other-host-names-of-the-gateway)).

> [!IMPORTANT]
> The operator MUST add the gateway host (exact) to the policy's `allowed_domains` — the credential grant the proxy injects still needs an exact egress-allowlist entry, exactly as the public host does.

- **Behind a corporate upstream proxy, the gateway must be reachable FROM that upstream**.
  - With `upstream_proxy_url`/`upstream_proxy_secret_ref` also configured, every forward dial (the gateway included) is CONNECTed through the corp proxy by the transport, never dialled directly.
  - A gateway the corp proxy cannot reach, but the sidecar can resolve and reach itself, is what `upstream_proxy_no_proxy` is for: list its host there and the gateway is dialled directly instead.
  - If the corp proxy is the only route to the gateway, leave it off the bypass list.
  - That routing choice is all the brokered route needs.

> [!WARNING]
> **Do not add the gateway to `internal_hosts` for the brokered route.**

- The route works without it whichever hop dials, and the lift is by host, not by route: it removes the private-address guard for that host on the ordinary path too.
- A sandbox `CONNECT` to the gateway host on another port (its port 22, say) passes the `allowed_domains` entry above and is refused `builtin:private-ip` by the guard; with the lift it is allowed (`rule_source: site-config:internal-host`).
- `internal_hosts` is for a private endpoint that is not a provider's configured gateway: "[Bedrock on a private endpoint](#bedrock-on-a-private-endpoint)" above is that case, its dials take the ordinary guard, and they do need the lift.
- Two invariants carry over unchanged: the `egress_redirects` lane above still points the AGENT'S OWN configuration (its `ANTHROPIC_BASE_URL`/`OPENAI_BASE_URL` env, or an equivalent harness setting) at a gateway independently of Wardyn's injection lane.
- An `egress_redirects` row can never be pointed *at* the gateway or the public provider host to swap an artifact-registry token onto model traffic.
- `planArtifactRedirect` refuses that redirect outright (audited `run.artifact.redirect`, `denied`) rather than handing the proxy two rules for one host, which `buildInjector` refuses at proxy start (a host carries one credential).

### Local model server

A `local_model` provider (#2957) is a model server you run on a laptop's host or an org GPU node: Ollama, a llama.cpp server, LM Studio or vLLM.
Runs reach it only through the run proxy's brokered LLM route, which holds every request to the provider's model allowlist.
No provider of this kind registered means today's behaviour, unchanged.

| Field | What it says | Rule |
|---|---|---|
| `base_url` | The server's root, as the proxy sees it | `http://` or `https://`, no path, no credential, not `localhost` or a loopback literal |
| `local.models` | The exact model names runs may use, tag included | 1 to 64; no `/` (a registry or namespace) and no `:cloud` or `-cloud` tag |
| `local.max_context` | Cap on a request's `options.num_ctx` | 0 = 32768 |
| `local.max_output` | Cap on `max_tokens`, `max_completion_tokens`, `max_output_tokens` and `options.num_predict` | 0 = 32768 |
| `local.keep_alive_seconds` | Cap on `keep_alive`; a negative ("forever") value is capped too | 0 = 1800, at most 86400 |
| `local.allow_on_laptop_runners` | Runs on a person's own runner may use the server on that computer | Default `false`; `true` needs `base_url` on `host.docker.internal` |
| `auth` | How each person's own token is sent, when the server wants one | Unset = no credential at all |
| `harnesses[].model` | The model that agent asks for | Required; one of `local.models` |

1. Bind the model server where the proxy can reach it but the network cannot: on a laptop, the Docker host (`http://host.docker.internal:11434` under Docker Desktop); on a node, its private address.
2. Pull every model yourself on that machine. A run can never pull, push, create, copy or delete one.
3. Add the row in Settings → Model providers (kind Local model server), or `GET /api/v1/model-providers`, add it and `PUT` the list back; a `PUT` replaces the whole list. The row:
   `{"id":"laptop-gpu","kind":"local_model","base_url":"http://host.docker.internal:11434","local":{"models":["qwen2.5-coder:7b"]},"harnesses":[{"harness":"claude-code","model":"qwen2.5-coder:7b"},{"harness":"codex-cli","model":"qwen2.5-coder:7b"}]}`
4. Grant it to people as any other provider; with no `auth`, nobody has anything to connect.

What a run may call on the server (every other method and path is refused `403 egress_denied` and audited `brokered:local-model`):

| Method | Path | Note |
|---|---|---|
| `POST` | `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/responses`, `/v1/messages` | Body `model` must be on the allowlist |
| `POST` | `/api/chat`, `/api/generate`, `/api/embed` | Same |
| `GET` | `/v1/models`, `/api/tags` | The answer is filtered to the allowlist |
| `GET` | `/v1/models/<name>` | Only an allowlisted name |

- The model name is matched exactly. A body with a second spelling of `model`, no `model`, or one that is not a single JSON object is refused `400 request_not_inspected`.
- A bound replaces only its own value's bytes. The prompt is never rewritten or reordered, so the server's prompt cache still matches.
- The route sets no deadline on the server's first byte: a cold model load of 30 s or more is waited for.
- The server's host is refused on every other lane (a plain `CONNECT` or forward request), whatever the policy allows.
- The private-address guard is lifted for this route and this address alone: the registered host and port may answer on the Docker bridge's gateway address (the Docker host). The control plane, loopback and link-local stay refused.
- With `auth` set, each person's own token rides as a custom endpoint's does, and the host joins the run's allowlist so the token can be attached. Over `http://` it crosses the network unencrypted, so a write with `auth` over `http://` is refused unless the host is `host.docker.internal`, `gateway.docker.internal` or a private IPv4 address (10/8, 172.16/12, 192.168/16, 100.64/10): use `https://` to send a token off this machine.
- Claude Code gets the allowlisted model for every tier (`ANTHROPIC_MODEL` and the opus, sonnet and haiku defaults), so no background call names another.
- A run placed on a person's own runner is refused (`ProxyConfig.LocalModels`) unless `local.allow_on_laptop_runners` is `true`.

#### On a person's own runner

With `local.allow_on_laptop_runners: true` (off by default; set it with the switch on the Local model server form in Settings › Model providers, or in the API), a run on a person's own runner uses the model server on that computer, such as Ollama on `127.0.0.1:11434`.

- What it opens: on native Docker, a listener on the Docker bridge's gateway at that one port, forwarded to the computer's loopback at the same port. It opens with the first flagged run and closes when the last one ends or the runner stops.
- To whom: only the proxies of those flagged runs, by their container addresses. Any other container or process that reaches the gateway is closed before a byte is relayed.
- The person allows the port on their own runner: `wardyn-runnerd --local-model-port 11434` (or `local_model_port` in `runnerd.json`). Until they do, the run is refused with `runner_local_model_port_not_allowed`.
- Only a run granted the provider reaches it: its proxy admits the relay address for that host and port alone, with the same routes, allowlist and caps as above.
- An organisation's runner is refused (`placement_credential`). A wardyn-runnerd without the relay refuses the run with `runner_proxy_setting_unsupported`, naming `local_model_relay`.
- On Docker Desktop and other VM-backed engines the engine already routes to the computer's loopback, so the flag opens nothing there; any container on that engine reaches the loopback as before.
- A server bound to every address already holds that port there, so the run is refused at create: bind it to `127.0.0.1`.

> [!IMPORTANT]
> **Upgrade note.** Move the proxy image pin with wardynd, image first, before you add a `local_model` provider.
> wardynd writes `local_models` into the proxy's config for those runs only, and an older proxy refuses that key at startup.

## Site config: artifact overrides, probes and directory autocomplete

### Upgrading from `artifact_overrides`

- A site-config document saved before 0.4.5 used `artifact_overrides: {"npm": {"base_url": "..."}, ...}`.
- Migration `0030` rewrote the stored row on the first boot after that upgrade.
- `PUT /site-config` refuses a body that still has `artifact_overrides` (400 `site_config_request_invalid`, naming the field), and `wardyn site-config set` refuses such a file locally, before it sends anything. Rewrite the file as `egress_redirects`, or run `wardyn site-config get` and save its output.
- A PUT that does not MENTION a field added after v0.6.6 (`internal_hosts`, `upstream_proxy_no_proxy`) leaves the stored value alone rather than clearing it.
- So an older SDK/CLI's get-edit-apply round trip can no longer erase a field its struct has no name for (`carryForwardUnnamedSiteConfigFields`, [`internal/api/site_config.go`](../internal/api/site_config.go)).
- To clear one deliberately, send it explicitly as `[]` or `null` — the body naming a field is what decides it.

### Integrations are not part of this round-trip

- `integrations` are the rows behind **Settings**' Model provider card and behind the git credential lanes on the Workspace Providers screen (which is where the retired Git host card's lanes moved in 0.7.2).
- It also holds generic rows stored under an earlier release.
- The field lives on the SAME `SiteConfig` document `GET`/`PUT /site-config` reads and writes, but does not travel through this door.
- `PUT /site-config` 400s outright on a body carrying a non-empty `integrations` ("integrations are managed through their own endpoints, not PUT /site-config") and always carries the STORED integrations forward onto whatever it persists, regardless of what the body sent (`handlePutSiteConfig`, [`internal/api/site_config.go`](../internal/api/site_config.go)).
- Same whole-document-replace reason as above: an older client that `get`s a config saved before `integrations` existed, then `set`s it back unmodified, would otherwise silently delete every stored integration.
- The practical edge: once any integrations are stored, a fresh `wardyn site-config get > corp-baseline.json` captures them too.
- The client strips them back out on the way in (`PutSiteConfig`, [`pkg/client/families.go`](../pkg/client/families.go)) so the `set` half does not 400 on its own capture.

> [!IMPORTANT]
> That strip also means **`set` never restores an integration** — the ones in the file are dropped, the stored ones carried forward untouched.

- `wardyn site-config set` prints a warning naming how many it dropped.
- `set` leaves the assistant settings as stored too, and warns when the file's differ. A provider the file changes or removes loses its assistant mark.
- Manage integrations through their own routes (`GET /api/v1/integrations`, `PUT`/`DELETE /api/v1/integrations/{id}`).
- `set` also decodes the file strictly (`DisallowUnknownFields`, the same validator the server runs).
- On a whole-document replace a typo'd key would leave the real setting out of the body and delete it, so a misspelled field fails on the host, before anything is sent.
- **Optional `If-Match`.**
  - `GET /site-config` returns an `ETag` (a content hash of the document).
  - A `PUT` carrying it back as `If-Match` is refused `412` if the document changed underneath — two admins editing the same config, or a stale `corp-baseline.json` applied after someone else's `PUT` landed.
  - Omitting `If-Match` works exactly as before, and `wardyn site-config set` today sends none.
  - On `412`, re-`GET`, re-apply the change on top, retry.

### Testing it: two probes, not a courtesy button

- Wardyn otherwise has no test-connection buttons: it cannot dial a stored credential, so a green tick would mean "we wrote it down" while reading as "we checked".
- `POST /api/v1/site-config/test-proxy` and `POST /api/v1/site-config/test-redirect` are the deliberate exception, on the same footing as the GitHub ref-ruleset check ([TRY-IT.md](TRY-IT.md)): the check is real.
- Each launches a throwaway, one-shot confined sandbox, makes an actual outbound request through it — the same path a real run's egress takes — and tears it down.
- Both are **admin-only** (a member 403s) and **audited** (`site_config.proxy.test` / `site_config.redirect.test`); the audit row carries the host(s) probed and the outcome, never the proxy URL, which may legitimately carry a credential.

```sh
curl -s -X POST http://localhost:8080/api/v1/site-config/test-proxy \
  -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN"

curl -s -X POST http://localhost:8080/api/v1/site-config/test-redirect \
  -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"from":"https://registry.npmjs.org/"}'
```

- `test-proxy` needs no body and runs whether or not an upstream proxy is configured — with one it proves the chain works, without one it proves direct egress works, and it says which path it took.
- It goes out through the sandbox's normal egress, which dispatch already chains to the configured upstream.

- It dispatches the published `agent-base` image (a plain curl task) at the STRONGEST confinement class this host's runner actually advertises.
- It never uses the operator's configured floor, because the question is whether egress works, not whether the floor is enforceable.
- An admin floor above what this host's runner advertises — CC2 with no RuntimeClass registered, say — otherwise fails the probe before it reaches the network, reading as a proxy problem it is not.
- See `not_run` below and the setup checklist's confinement-floor warning row.
- It also accepts an optional `{"url": "https://…"}`:

```sh
curl -s -X POST http://localhost:8080/api/v1/site-config/test-proxy \
  -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://intranet.corp.internal/health"}'
```

- That is for hosts with no public internet — internal-only or air-gapped deployments, where none of the default targets will ever answer.
- A custom target proves strictly less, and the response says so: Wardyn cannot match a known payload, so it only reports that the request completed.
- The URL is validated the way any stored site-config URL is (http(s) only, a real host, no shell metacharacters) and rejected before a sandbox launches; it is not stored and changes nothing about later runs.
- Two details of *how* it decides, both of which change the answer on a corporate network:
  - **It does not use github.com.**
    - Plenty of organisations block GitHub outright, and a false "no internet" from a working network is worse than no check at all.
    - The targets are the endpoints Windows (NCSI) and Firefox use for their own connectivity detection.
    - Several are tried; one blocked endpoint does not fail the probe.
  - **It checks the response body, not just the exit code.**
    - A corporate block page or captive portal is a perfectly well-formed HTTP 200, so an exit-code-only probe reports success while egress is firmly shut.
    - Each target publishes a fixed payload; the probe matches it.
    - A reply that arrives but does not match is reported as blocked, naming interception as the cause.
- `test-redirect` takes `{"from": "..."}` naming an entry already in the stored `egress_redirects` (404 if it names none — `from` only ever *selects* a stored row).
- A row not in use answers `422` and nothing launches:
  - `egress_redirect_unsafe_url`: a URL has userinfo, a query string or a fragment.
  - `egress_redirect_refused`: an earlier redirect's token for the same host has another credential or port. Test asks this for a run that reaches only this row's public hosts; a run that reaches more can get another answer.

> [!IMPORTANT]
> **It never dials a caller-supplied target**: the probe target always comes from the stored row, never the request body, or the endpoint would be an SSRF gadget with a friendly label.

- It runs two fetches in one sandbox.
- The mirror (`to`) goes through the normal path, then the public endpoint (`from`) again with the proxy deliberately bypassed — to catch a redirect that's configured but not enforced.
- A row with a token (`token_secret_ref` or `token_integration_ref`) is fetched with that token, injected by the proxy exactly as a run's is: it never enters the probe sandbox, the response or the audit row.
- Both return `200` with `{"state", "detail", "elapsed_ms"}`.
- `test-proxy` adds three qualifiers so a client never has to string-match `detail`:
  - `via` (`proxy`/`direct`);
  - `intercepted` (`blocked`'s captive-portal flavor — something answered, just not with the published payload);
  - `custom` (a caller-named URL with no known payload, so `reached` is the weaker "request completed" claim).
- Both endpoints may also carry `warning` (below).

| `state` | Means |
|---|---|
| 🟢 `reached` | The path works — proxy or mirror reachable, and for a redirect, the public host is correctly *blocked* when dialed directly. |
| ⛔ `blocked` | Could not reach the proxy or the mirror; see [below](#blocked). |
| ⛔ `bypass` | **The one that looks fine but isn't** (`test-redirect` only); see [below](#bypass). |
| 🟡 `no_runner` | No runner is configured; there's nothing to launch a probe with. Not an error, and not a guess. |
| 🟡 `not_run` | A runner IS configured, but the throwaway sandbox never got to running the probe — an image pull failure, or a confinement class this host can't enforce. |
| | Distinct from `blocked`: `blocked` means the probe DID run — usually observing a real network fact, and otherwise saying in `detail` that nothing was learned; `not_run` means nothing was learned either way. |
| | Setup's gate treats it the same as `no_runner` (unlocks Next with a neutral note, never a click-past). |
| 🟡 `timed_out` | The probe sandbox started and the task launched, but the run never reported completion within the wait budget (90s) — provably **not** a network verdict, unlike `blocked`. |
| | `detail` names the sandbox agent's own observed status at the deadline and `WARDYN_CONTROL_PLANE_URL` to check. Usual cause: the run's recording upload hanging against an unreachable control plane — see "Recording upload path on Kubernetes" below. |

- The recorder's upload bound ships inside the agent images.
- An image pinned through `WARDYN_AGENT_IMAGES` must be rebuilt from 0.6.6 or later (or use the published `agent-base:0.6.6` or a newer tag).
- Prefer the current release's, since a pre-0.7 image also lacks `/home/agent/drive` and silently breaks writable drives.
- Otherwise its recorder keeps the pre-0.6.6 60s upload tail.
- A probe is bounded well under two minutes and reclaims (kills) its sandbox if the run doesn't finish in time, so a wedged probe can never hold one open.
- **`warning` (both endpoints, `omitempty`).**
  - Set alongside a `reached` verdict when the probe's OWN session recording never reached the control plane even though egress worked — the "probe passes, recordings silently vanish" case.
  - Present only when a `RecordingStore` is configured and the runner advertises session recording; absent (never an empty string) otherwise.
- **Recording upload path on Kubernetes.**
  - Every exec-mode run's task is wrapped by `wardyn-rec`, which PUTs the recording to the proxy pod in parts while the run goes on and flushes the rest at exit (`http://wardyn-proxy:3128/wardyn/v1/recordings/<runID>`, then `…/parts/<n>`), which forwards it to `WARDYN_CONTROL_PLANE_URL`.
  - In an image without asciinema the recording is a plain log. The log so far goes up after 5 minutes, then after waits that double up to 12 hours, and the log again at exit; each upload replaces the last. A log that has not grown goes up again after 12 hours, so retention keeps it while the run goes on. An upload holds at most the first 64 MiB, and a longer log ends with a line that says it was cut. A log that is still empty is not uploaded until exit, so a run that has printed nothing has none while it goes on. A run lost before its first upload leaves no recording.
  - The chart points this at the control plane's in-cluster Service FQDN, on the internal TLS port ([Control-plane to proxy TLS](#control-plane-to-proxy-tls)).
  - Delivery failure is deliberately non-fatal to the task, but it can hold a finished task's exit. Each attempt has its own timeout, 20 seconds plus the time its size takes at 2 Mbit/s: about 4.6 minutes for 64 MiB ([`cmd/wardyn-rec/main.go`](../cmd/wardyn-rec/main.go)). An upload under way at exit is waited for first, and a final one that got no answer or a server error is tried again for up to 30 seconds, the last attempt then running to its own timeout.
  - A cluster-wide baseline default-deny NetworkPolicy or a mesh authorization policy can drop the proxy-pod → control-plane hop even with the ambient-deny ack in place (`WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY`, "[Kubernetes: known gaps](operations/kubernetes-known-gaps.md#kubernetes-known-gaps)" below).
  - Wardyn's own per-run NetworkPolicy allows are additive only within the namespaced policy model and cannot override a platform-applied deny elsewhere.
  - The probe's `warning` field and `timed_out` state are how you find out.

#### `blocked`

- Could not reach the proxy or the mirror.
- `detail` names the real cause — DNS failure, connection refused, TLS failure, timeout, or curl's own exit code — never a generic "failed".
- It also carries the one case where the mirror answered but the direct dial of the public host produced no connection fact at all to read.
- That means a `from` curl cannot dial — a space, a path, an unsupported scheme.
- `detail` then says the redirect was NOT tested, and the setup gate stays held, because an untested redirect must never render as `reached`.

#### `bypass`

- **The one that looks fine but isn't.**
- The mirror answers, but the public host it's supposed to replace is *also* still reachable, directly, from a sandbox.
- The redirect is configured but not enforced.
- A run can silently pull from the internet instead of the mirror, and every other signal — the row is filled in, the mirror answers — looks exactly like a working redirect.
- "Reachable" means the public host **answered** — any HTTP status, a 403 included, or a TLS-level reply — not that the fetch succeeded.
- A host that answers `403` is one the confinement class did not block, and so is one that merely **accepted** the TCP connection and then stalled.
- The probe reads curl's own `num_connects`, because a timeout alone cannot tell an accepted-then-tarpitted dial from one that never left the sandbox.
- `test-redirect` only.

### Directory autocomplete: outbound calls to Entra and Graph

- Everything above this line is **sandbox** egress — what a run may reach, brokered by the proxy sidecar.
- `WARDYN_DIRECTORY_PROVIDER=entra` opts into something different in kind, and it is written here so it is never discovered as a surprise in a firewall log.
- **wardynd itself** makes outbound HTTPS calls to `login.microsoftonline.com:443` (the app token) and `graph.microsoft.com:443` (the search), from the control-plane process.
- Not sandbox egress.
- Not proxied by the egress sidecar, not covered by a run policy's `allowed_domains`, and not subject to the proxy's IP guard.
- It is the same class as the daemon's existing server-side IdP calls — OIDC discovery, the token exchange, the JWKS fetch.
- An egress-restricted control plane has to permit those two hosts explicitly or every search fails.

> [!WARNING]
> **What enabling it grants, plainly: read of the WHOLE directory.**
> Not a scoped slice — the connector authenticates as an application and can enumerate users and groups tenant-wide (`User.Read.All` + `Group.Read.All`; App Roles too where `Application.Read.All` was consented).

That is a real expansion of Wardyn's minimal-reach posture, so:

- It is **default OFF.**
  - Unset, there is no connector, no token, no Graph call, and every "who" field is the free-text input it has always been.
- The consent is performed by a **tenant admin in Entra**, never by Wardyn — application permissions cannot be self-granted, and an operator who does not want this simply does not consent.
- **Who can read it through Wardyn:** `GET /api/v1/access/directory/search` is on the `securityOps` tier — admins and security admins.
  - A member gets 403.
  - That disclosure is deliberate and bounded: a security admin assigns governance to these very people, and this is a read that changes nothing.
- **What is retained: nothing.**
  - Suggestions live in a 60-second in-memory LRU in the daemon process and are never written to Postgres, never to the audit log.
  - Individual searches are deliberately **not** audited — one row per keystroke would make the append-only log a record of every name an admin ever typed.
  - Connector **failures** are audited (`directory.search.fail`), with the provider, the failing operation and the upstream status — never the query.
- **Retracting it is one variable.**
  - Unset `WARDYN_DIRECTORY_PROVIDER` and restart: the connector is gone, the endpoint answers `503 {"code":"directory_unconfigured"}`, and the console degrades every picker back to a plain text input with no error.
  - Revoking the admin consent in Entra retracts it from the other side.
- Credentials default to the OIDC app registration with the tenant derived from the issuer, so the common case is the one variable above.
- A **public** OIDC client (PKCE, no secret) and a deployment with no OIDC at all can both do neither.
- Either one is a **boot refusal** naming what to set rather than a 503 an admin discovers by typing.
- See `WARDYN_DIRECTORY_CLIENT_SECRET` in [ENV.md](ENV.md).

## Toolchain-fidelity environment

Moved, with the sections that followed it here, to [build-images.md](operations/build-images.md).

## Secrets from files (Vault Agent / CSI)

Moved, with the sections that followed it here, to [secrets-and-keys.md](operations/secrets-and-keys.md).

## Renamed in 0.8

- The non-admin tier's name changed from `member` to `user` across 0.8's tier-rename work (#608), and 0.8 follows it with a matching server rename sweep (#617).
- The sweep is mechanical, no behaviour change, and never a wire alias: an integration built against the old names gets a `404`/`400` on 0.8, not a warning.
- History is not rewritten — an audit row written before 0.8 keeps its pre-0.8 action and field names forever; only what the server emits GOING FORWARD changed.

| Surface | Before | After |
|---|---|---|
| The toggle ("view as member"/the user view) | `POST /me/member-mode {"enabled":bool}` | `POST /me/view {"view":"user"\|"admin","user_type":"…"}` |
| `/me` fields | `member_mode`, `member_mode_no_credential`, `member_preview_available` | `user_view`, `user_view_no_credential`, `user_preview_available` |
| Audit action | `auth.member_mode` | `auth.user_view.set` (dual-emitted through 0.8.x only) |
| `authz.denied` datum | `member_mode: true` | `user_view: true` |
| `authz.denied` reason | `byoi_member` | `byoi_user` |
| Go: `runner` package | `MemberMountPolicy`, `SandboxSpec.MemberMountRoots`, `ParseMemberMountPolicy`, `ValidateMemberMount`, `ValidateMemberMountSource`, `deniedMemberSegment`, `memberCeilingRoots`, `validateMemberSource` | `UserMountPolicy`, `SandboxSpec.UserMountRoots`, `ParseUserMountPolicy`, `ValidateUserMount`, `ValidateUserMountSource`, `deniedUserSegment`, `userCeilingRoots`, `validateUserSource` |
| Go: `internal/auth/oidc` | `SetMemberMode` | `SetUserView` (grew a `typeID` parameter, #835) |
| Go: `internal/api` | `auditMemberPolicyDrops`, `authorizeMemberDecision`, `boundMemberSpec`, `denyMemberCapability`, `denyMemberDrive`, `denyMemberGovernance`, `denyMemberRequest`, `denyMemberRunQuota`, `denyMemberSeededImage`, `denyMemberWorkspaceProviders`, `filterMemberGrants`, `handleSetMemberMode`, `memberDropsIntegration`, `memberEnvSecretIsAdminOnly`, `memberModeRequest`, `memberModelAccess`, `memberMountAllowed`, `memberMountPosture`, `memberPreviewApplies`, `memberSafeCapabilities`, `memberSafeIntegration`, `memberSafeIntegrations`, `memberSourcesAllowed`, `memberVisibleOperatorSecretNames`, `narrowMemberInlinePolicy`, `redactSetupStatusForMember`, `redactSpecForMember` | `auditUserPolicyDrops`, `authorizeUserDecision`, `boundUserSpec`, `denyUserCapability`, `denyUserDrive`, `denyUserGovernance`, `denyUserRequest`, `denyUserRunQuota`, `denyUserSeededImage`, `denyUserWorkspaceProviders`, `filterUserGrants`, `handleSetUserView`, `userDropsIntegration`, `userEnvSecretIsAdminOnly`, `userViewRequest`, `userModelAccess`, `userMountAllowed`, `userMountPosture`, `userPreviewApplies`, `userSafeCapabilities`, `userSafeIntegration`, `userSafeIntegrations`, `userSourcesAllowed`, `userVisibleOperatorSecretNames`, `narrowUserInlinePolicy`, `redactSetupStatusForUser`, `redactSpecForUser` |
| CLI: approvals | `approvals list\|get`, `approve <id>`, `deny <id>` | `wardyn approval list\|get\|approve\|deny` — clean break, no alias, 0.8.4; `--reason`, `--scope`, `--until` unchanged |
| CLI: run logs | `logs <run-id>` | `wardyn run logs <run-id>` — clean break, no alias, 0.8.4 |
| CLI: sessions | `sessions list\|revoke` | `wardyn session list\|revoke` — clean break, no alias, 0.8.4; `revoke` still takes exactly one of `--sub` or `--all` |
| CLI: upsert verb | `drive apply`, `governance apply`, `preset apply` | `wardyn drive set`, `wardyn governance set`, `wardyn preset set` — clean break, no alias, 0.8.4; `set` is the one upsert verb, as it already is on `policy`, `secret` and `site-config` |

- `denyMemberField` — the old shared helper this table's first cut of the sweep named — does not appear in the 0.8 column.
- It is RETIRED, folded into `refuse`/`authz.Deny` ([`internal/api/refusal.go`](../internal/api/refusal.go)) by #736 (every refusal through one emitter).
- Every site that called it now calls `s.refuse(w, r, authz.Deny(...))` directly, and the `authz.denied` marker moved with it from the now-deleted `authzDeniedDatum` ([`internal/api/membermode.go`](../internal/api/membermode.go)) into `internal/authz.Datum`.

**Not renamed in this pass** — each is a separate, later issue, so the old name is still correct until its own PR lands:
- The People/Getting-Started copy, and the rest of this
  file's own "view as member" prose ([Exercising member mode as an
  admin](operations/member-mode.md)) — #620, the docs pass.
- The `classMember` route-classification identifier (`internal/api`'s authz
  matrix) — a tier classification, not this feature; out of scope.

## Upgrades

The steps a single release needs are in [CHANGELOG.md](../CHANGELOG.md), under that release's "Before you upgrade".

The 0.10 line is end-of-life and gets no further fixes, security fixes included. Upgrade a 0.10 install to 0.11.2 or later.

> [!IMPORTANT]
> **Upgrading to 0.9 removes three compatibility behaviours.**

- A `member` role (`=member` in `WARDYN_OIDC_ROLE_MAP`, or the default role) refuses boot: remap it to `user` or a user type id.
- The `MEMBER` spellings of the `USER` variables refuse boot ([ENV.md](ENV.md#removed-in-09)).
- A plain `http://` OIDC issuer under TLS refuses boot. A mesh that encrypts the internal issuer may set `WARDYN_OIDC_INTERNAL_ISSUER_PLAINTEXT=mesh`; the public issuer has no opt-out.
- A remote-hosted runner whose limits the upgraded server cannot measure takes no run until they are set: `wardyn runner remote list --no-limits`, then `wardyn runner remote propose <id>` and `wardyn runner set <id>` ([runner pools](operations/runner-pools.md#a-remote-hosted-runners-limits)). `make setup` does this for its own stack.
- After an upgrade, setup status shows a "Runner limits" warning, for operators only, while any runner has none. `wardyn runner list --all --no-limits` and `wardyn runner remote list --no-limits` list the runners without limits.
- After an upgrade, setup status (`wardyn setup status`, and the console's setup review) shows "Defaults changed by this upgrade", for operators only: each default changed since the release this deployment last ran, through 0.9.3, that reaches this deployment's own configuration, with what to set for the old behaviour. wardynd records each release it boots in `deployment_versions` (migration `0190_deployment_versions`), and the list stays until the next upgrade. The CHANGELOG's section of the same name lists every such change, 0.10.0's included.
- Self-hosting a runner needs the `self_host_runner` permission since 0.9.1. An estate that took 0.9.1's migration while its only claimed runners were ones an admin minted started closed. Setup status then shows a "Self-hosted runner tokens" warning, and the grant for everyone is `POST /api/v1/permissions/grants` with `{"subject_type": "all", "capability": "feature", "value": "self_host_runner", "effect": "allow"}` ([capabilities](operations/capabilities.md#self_host_runner)).
- If `wardyn runner remote propose` says the runner reports no CPU or memory, the message names the read that failed: grant the node read with `k8s.readNodes=true`, or create a ResourceQuota in the runs namespace that sets `requests.cpu`, `requests.memory` and `requests.ephemeral-storage`, then propose again.
- An existing `go` redirect now keeps Go's checksum database on: `GOSUMDB` is `sum.golang.org <to>/sumdb/sum.golang.org`, so a mirror that does not proxy `/sumdb/` fails its runs' module downloads until the redirect sets `go_checksum_db_off` (see the `go` redirect notes under Corporate network egress).
- First run `wardyn setup status --pre-upgrade`. It reads this shell's environment: load the Compose or desktop env file (`set -a; . FILE; set +a`), or give a chart's values as `--role-map` and `--default-role`. Exit 0 is clean, 1 leftovers. It checks the first two breaks only, a `member` role and a `MEMBER` variable spelling; check the issuer URL yourself.

- Migrations are **forward-only**.
- `internal/db` records each applied filename in `schema_migrations` and applies anything new on boot, under an advisory lock so concurrent starts do not race.
- There are no `down` migrations or downgrade path.
- A rollback to an older wardynd against a migrated database is unsupported, and wardynd itself refuses it.
- A boot that finds a `schema_migrations` row it does not ship stops before writing anything, naming the newest unknown file.
- That covers `helm rollback` and a pinned older image, not only `install.sh`.
- Restore the dump ([rehearsal](../scripts/rollback-drill.sh)).
- `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true` is the break-glass past the refusal; it does not make the older binary understand the newer schema.
- One name is a known exception, not a downgrade.
- 0.7.12 databases record `0065_secret_envelope_v1.sql` (this tree ships the byte-identical file as `0069_secret_envelope_v1.sql`, freeing
  0065-0068 for migrations added after the 0.7 branch point).
- `internal/db`'s `retiredMigrations` table accepts that row — the supported 0.7.12 -> 0.8 upgrade boots normally.

> [!WARNING]
> **Upgrading from 0.7.11 or earlier converts every stored secret, once, and it cannot be undone without the backup.**

- `0069_secret_envelope_v1` adds the envelope columns.
- The first boot of 0.7.12 or later re-seals every existing (pre-envelope, age-encrypted) row of `secrets` as envelope v1 — before it reads its own boot keys, which live in the same table.
- It runs as one transaction under its own advisory lock (`db.SecretConvertLockKey`): a second replica starting at the same moment waits, then finds nothing left to convert, and every later boot converts nothing.
- After it commits, an older wardynd can read none of these rows.

There is **no rolling upgrade across this release**:

```sh
# 0. Take the Postgres dump (see Backup) AND confirm you hold the age key. The
#    dump plus that key is the ONLY way back to an older wardynd afterwards.
# 1. Stop EVERY older replica — one-instance locking cannot see it under
#    WARDYN_HA. An older binary still running keeps writing
#    pre-envelope payloads, which the new version refuses by name ("an older
#    wardynd is still writing"). A NEW name it wrote is converted at the next
#    restart;
#    a name it REPLACED is overwritten in place and must be set again.
# 2. Start the new version with the SAME WARDYN_AGE_KEY. The log says how many it converted:
#    INFO wardynd: converted stored secrets to envelope v1; … secrets=7
```

- **A row the key cannot decrypt stops the boot**, naming it —
  `v0 conversion ABORTED after 2 of 9 rows (nothing committed …): (owned_by="", name="github-app-key") does not decrypt with WARDYN_AGE_KEY`.
  - Nothing was converted and the older binary still reads the store.
  - Set the key that row was written with, or delete that one row if it is dead, and start again.
- **`WARDYN_AGE_KEY` unset now refuses to start** while any row is sealed under an
  age key (pre-envelope or `local:`), instead of minting an ephemeral key that
  would strand them all.
- **Starting 0.7.11 or earlier over a converted database fails closed** with a
  line that looks like an age-key problem but is not one:
  `load secret "wardyn-signing-key": pg secretstore: decrypt wardyn-signing-key: age decrypt: failed to read header: parsing age header:`
  followed by `file is empty` or by `unexpected intro: "…"`.
  - Either ending means the row is not an age payload at all: it is envelope v1, which that binary cannot read with any key.
  - The row is not empty ("file is empty" is age's wording for "no line break found"), and the quoted bytes are the start of its AES-GCM ciphertext.
  - The older binary changes no stored secret before it exits.
  - **Do not rotate or replace `WARDYN_AGE_KEY`.**
  - Start 0.7.12 or later again with the same key, or restore the pre-upgrade dump (step 0) before you run the older version.
  - A wrong key reads differently: `age decrypt: no identity matched any of the recipients`.
  - Over a database 0.8.6 or later migrated, the older binary stops earlier, at its boot audit check: `migrate: db: the audit chain canary could not append a row`, ending in `audit_events: rows are appended only through audit_append()`.
  - The audit conversion is one-way (see "Stopped-writer upgrade"); the meaning and the remedy are the same: start the newer release again, or restore the pre-upgrade dump before you run the older version.

> [!NOTE]
> **A release that changes the session payload signs every SSO human out, once.**

- `decodeSession` requires an exact `SessionCodecVersion` match ([`internal/auth/oidc/session_codec.go`](../internal/auth/oidc/session_codec.go)), so a cookie minted by an earlier release decodes as no session and the human signs in again at their next request.
- Grants, group snapshots and governance assignments are read from the database, and admin-token and API-token auth carry no session cookie, so only the login is lost.

```sh
git pull && make compose-build          # rebuild wardynd at the new revision
docker compose -f deploy/compose/docker-compose.yaml up -d wardynd
```

- Take the Postgres dump above **before** the restart; that dump is the only
  rollback you have.
- Agent images are built separately — `make agent-images`
  rebuilds them.

> [!IMPORTANT]
> **`/home/agent/drive` is reserved: it is refused as an authored mount target.**

- The whole subtree is refused to every policy `workspace_mounts[].target`, `workspace_repos[].target` and workspace `local_dir` source target (`ValidateAuthoredTarget`, [`internal/runner/mount.go`](../internal/runner/mount.go)).
- A stored workspace is re-checked at run-create and refused `422`.
- A stored policy row is not re-checked on read: dispatch drops that mount and logs `wardynd: stored policy binds the reserved user-drive target; dropping that mount` at WARN, so the run starts one bind short and the member sees no error.
- Re-target any such row under `/home/agent`, `/work` or `/workspace`. Nothing migrates it for you.

> [!NOTE]
> On Helm, a **mixed-version rollout repeats that logout** for as long as both
> versions serve.

- A human who lands on an old replica is signed in, and the next
  request routed to a new one bounces them.
- It costs logins, not containment — the
  old binary never accepts a cookie the new one refuses, only the reverse — but
  plan the window.
- `--wait` (below) is what keeps it short.

### Upgrading to 0.12.0: Key Vault pinned versions

- Stop every older replica first; the chart's `Recreate` strategy does.
- Each Key Vault credential moves to a new Key Vault name at its first save under 0.12.0, and an automatic token renewal counts. This move soft-deletes the old name and never purges it, even with `WARDYN_AZURE_KV_PURGE=auto`; the vault purges it when its retention ends.
- A day after upgrading, run `wardynd -reconcile`. It lists each old name soft-deleted this way, with the days until the vault purges it. It also lists any old name left in place because its removal was skipped or failed, and then exits non-zero. Once a second run lists the same name, delete it in Key Vault without purging it.
- For an erasure request, also purge in Key Vault each old name `wardynd -reconcile` lists for that person: a later delete or erase purges only the credential's current name.
- To roll back by restoring a pre-upgrade database dump, see secrets-and-keys.md: recover the old names in Key Vault first, within the vault's retention.

### Upgrading to 0.11.1: repeating schedules

- Do not let a 0.11.0 replica serve a schedule's resume once a 0.11.1 one runs: stop every older replica first. The chart's `Recreate` strategy does this; on Compose, `docker compose up -d` replaces the single `wardynd` container.
- An older replica's resume picks the next start from its own clock, so it can move a schedule past a start the new sweep booked but has not recorded, which then stays unrecorded. The new sweep's authority checks narrow that window but do not close it.
- A start an older server booked but never recorded can be skipped once by a resume after it.

### Upgrading to 0.11.0: audit row hashes

- There is no rolling upgrade across 0.11.0: stop every older replica before the first 0.11.0 one starts. The chart's `Recreate` strategy does this; on Compose, `docker compose up -d` replaces the single `wardynd` container.
- An older replica still running after the upgrade writes format 2 rows too, because the database makes the row's hash. What breaks is that replica's verify sweep and checkpoint signer: they recompute every row with the old formula, report a chain break at the first format 2 row, and the signer stops until it restarts. The rows themselves are not damaged.
- Upgrade the organisation before its devices. A device that has not upgraded keeps sending format 1 rows, which the organisation still accepts.
- Update the CLI before you verify a new export: an older `wardyn audit verify` ignores the format and the salt, so it reports every format 2 row as altered and exits 1.
- The minimum reader of format 2 is the first stable 0.11.0, or 0.11.0-rc.4 (rc.3 does not read the format): the `wardyn audit verify` CLI, every organisation replica and every device. Upgrade the verifying clients and the organisation replicas first, then the devices. Format 1 rows still verify on 0.11.0 and later. A release that adds another audit format names its minimum reader in its notes, and says from which release the writer uses it.

### Upgrading to 0.10.2: drives from before the upgrade

- There is no rolling upgrade across 0.10.2: stop every older replica before the first 0.10.2 one starts. The chart's `Recreate` strategy does this; on Compose, `docker compose up -d` replaces the single `wardynd` container.
- Upgrade the organisation first, then upgrade and restart each Mac runner. Until a Mac runner is upgraded and restarted, the disk drives created before the upgrade on that Mac are held: listed, but a run cannot attach them. If a Mac's drives stay held after its runner restarted, restart the runner again.
- Docker volume drives created before the upgrade are held until an administrator releases them. After the old `wardynd` has stopped, restart dockerd (or confirm no drive removal was in flight), then call `POST /api/v1/admin/drives/legacy-docker/release`. The release is audited with your name as `drive.legacy_docker.release`; it answers `{released, event_id}`, and after an interrupted call it answers `{released: 0, replayed: [...]}` once it has delivered that call's record. Every server also retries an interrupted call's audit row once a minute, so the row is written even if nobody calls again, and a repeated call does the same on any runner target.
- A run created before the upgrade that attaches a held drive fails at dispatch ("Drive NAME is waiting for an administrator to finish the upgrade and cannot be used yet." for Docker, "Drive NAME is waiting for its Mac to be upgraded and restarted." for a Mac). Start it again after the release. A held drive still counts toward the per-person drive limit; a person at the limit can delete a held drive to make room.
- Migration `0299_drive_delete_fence` adds `user_drives.delete_issues`, `user_drives.legacy_unsettled` and the `drive_legacy_releases` table. If the app role is not one of the roles it grants to and does not pick up new tables through `ALTER DEFAULT PRIVILEGES`, grant it `SELECT, INSERT, UPDATE` on `drive_legacy_releases` as soon as the migration has run, or the release route fails.
- The migration marks every delete the older daemon left marked, including claims that never reached a runner, but not a delete it had already cleared after an error, which is why the holds exist. A 0.10.1 binary refuses to start over it (`db: this database records <N> migration(s) this wardynd does not ship`); to go back, restore the pre-upgrade dump.
- A kept work folder whose delete was claimed but never ran (a crash) stays marked deleting and hidden, still counting against its owner's drive limit, until an administrator deletes it.

### Before you upgrade: a large recording store

- Migration `0216` reads every stored recording once, so a large recording store in Postgres can need more than the default `WARDYN_MIGRATE_TIMEOUT` of 5 minutes.
- Each migration file is one transaction: a timeout rolls `0216` back, and the next boot starts it again, so boot keeps failing until the timeout is long enough.
- Raise it before you upgrade. The chart takes `h`, `m` and `s` units only.

| Install | How |
|---|---|
| Compose | Set it in `.env`. Compose passes it on. The override file below also works: name it with a second `-f` if you pass `-f` yourself |
| Helm | `--set env.WARDYN_MIGRATE_TIMEOUT=30m`, or a literal `extraEnv` entry. The startup probe follows it. Give `helm upgrade --timeout` more than the migration needs |

```yaml
# docker-compose.override.yaml
services:
  wardynd:
    environment:
      WARDYN_MIGRATE_TIMEOUT: 30m
```

### Upgrading a one-line install

- The recipe above assumes a checkout.
- An install created by `curl … | sh` has none — its compose file and `.env` live
  in `~/.wardyn` (or `$WARDYN_HOME`), and the installer's own closing banner says
  only *"re-run this installer at the new version"*.
- Re-running
  fetches the new release's compose file and bumps the image pins in `.env`
  (`WARDYN_AGENT_IMAGES` is **merged**, so an image you added by hand survives),
  while leaving your age key and your ports alone.
- A `WARDYN_WARDYND_IMAGE` or `WARDYN_PROXY_IMAGE` on your own registry is kept and named in the output. Mirror the new release and change its tag yourself.
- The first upgrade that finds no `WARDYN_PG_PASSWORD` in `.env` replaces the published database password with a random one, in the database and in `.env` ([ENV.md](ENV.md#wardyn_pg_password)). A host tool that connects with the old password needs the new one.
- It refuses outright rather
  than continue if `WARDYN_AGE_KEY` is missing, and it re-mints the admin token
  only when the existing one is empty or a placeholder.

What it does **not** do is
take the dump for you, and the forward-only rule is the same one:

```sh
WARDYN_VERSION="${WARDYN_VERSION:?set this to the release you are moving TO}"
cd ~/.wardyn                                             # or $WARDYN_HOME
docker exec wardyn-postgres pg_dump -U wardyn wardyn > wardyn-$(date +%F).sql
docker compose down                                      # keeps the Postgres volume
curl -fsSL "https://github.com/cjohnstoniv/wardyn/releases/download/v${WARDYN_VERSION}/install.sh" | sh
curl -fsS http://127.0.0.1:8080/healthz                  # or your WARDYN_UP_PORT
```

- That dump is your only rollback, for the reason at the top of this section.
- There are no `down` migrations, so re-running an OLDER installer against a
  database a newer wardynd has already migrated is unsupported — and `install.sh`
  refuses it.
- Installers already published compare major.minor.patch only, so they do not refuse installing a release candidate over the final release of the same version.
- A downgrade is a refusal that writes nothing, so restore the dump
  onto the older version instead.
- An older compose file started by hand on the same volume cannot sign in to the database until its password is `wardyn-dev` again ([ENV.md](ENV.md#wardyn_pg_password)).
- `wardyn --version` says what CLI you have and `/healthz`'s `version` field
  says what the control plane is serving; check both before moving backwards.

The desktop tier is different again: its upgrade is an MDM rewrite of the two
image digests in `wardyn.env`, not a re-run of anything
([DESKTOP.md](DESKTOP.md)).

### Splitting the migrator and app roles (`WARDYN_PG_MIGRATE_DSN`)

- Single-DSN mode logs a NOTICE at every boot: wardynd's own role owns
  `audit_events`, so `DROP TRIGGER`, `ALTER TABLE … DISABLE TRIGGER` and
  `DROP TABLE` bypass the append-only guard.
- `WARDYN_PG_MIGRATE_DSN` is the fix —
  migrations run as an owner/migrator role, wardynd connects as a non-owner app
  role — and this is how to adopt it on a database that already exists.

> [!IMPORTANT]
> **Which role becomes which is the whole procedure, and it only works one way.**

- The role you have TODAY already owns every table, function and trigger, so it
  becomes the **migrator**.
- The role you create is the **app** role.
- Doing it the other way round — pointing `WARDYN_PG_MIGRATE_DSN` at a fresh "migrator" that
  owns nothing — fails on the first migration that touches an existing object,
  because PostgreSQL requires ownership for `ALTER TABLE` and for
  `CREATE OR REPLACE FUNCTION`.
- The list of migrations below names those that change something an earlier release created, so they need the migrator. Some add the app-role grants they need. It is not the grant checklist: step 4's `ALTER DEFAULT PRIVILEGES` gives the app role every table added after the split, but a migration can take some of that back on purpose. A new audit partition keeps only `SELECT`, and step 3c lists the tables a migration left with fewer verbs, such as `windows_licence_leases` (0427) and `drive_reclaim_unknown_holders` (0433).
- That is not hypothetical on a 0.6 → 0.7 upgrade.
- Every 0.6.x release ships
  through `0049`, so this path applies `0050`–`0062`, and most of it is exactly
  this shape:
  - `0050` (secrets), `0052` and `0060` (api_tokens, created back in
    `0045`), `0055` (workspaces) and `0062`, `0063`, `0064`, `0065`, `0072`, `0073` (approvals and
    `agent_runs`, both created in `0001`) are
    `ALTER TABLE` on tables an earlier release created.
  - `0050` also drops and
    re-adds a primary key, `0060`, `0062` and `0064` each drop and re-add a CHECK
    (`0062` widens `approvals.state` with `CANCELLED`, `0064` widens
    `approvals.kind` with `credential_reauth`).
  - `0063` adds the
    `agent_runs.status_detail` column, `0065` adds `agent_runs.autonomy_level`, `0072` adds the
    run-limit columns (`ends_at`, `wait_budget_sec`, `run_limits`, `unit_id`), `0073` the
    lease columns (`lost_at`, `lost_reason`, `ending_soon_for`, `ending_soon_sec`).
  - And `0056`, `0057` and `0058` are three successive
    `CREATE OR REPLACE`s of the chain function `0047` created, each re-creating its
    trigger on `audit_events`.
- (`0053` alters `role_mappings`, which `0051` CREATES
  two migrations earlier in the same run, so it is not an instance of the hazard.)
- The same shape recurs one release later: `0067` adds `user_drives.object_scheme`.
  - `user_drives` itself was `0054`'s table — created inside the already-shipped
    0.7 line, not this upgrade's own batch.
  - So an install carried forward from a
    released 0.7.x hits the identical ownership requirement on its next upgrade.
  - As does `0069`, which adds the envelope columns to `secrets` (`0001`'s table),
    and `0070`, which adds `ssh_public_keys.capped` (`0033`'s table).
- `0074` does
  too: it renames the stored `member` tier to `user`, re-adding the role CHECK on
  `api_tokens` (`0045`'s table), moving the role default there and on
  `ssh_public_keys` (`0033`'s, whose `0070` cap it re-creates), and altering
  `role_mappings` (`0051`'s).
- So does `0075`, which re-adds the `approvals.kind`
  CHECK (`0001`'s table) with `push_content`, and `0076`, which adds `agent_runs.model_provider_id`.
- 0.8's user types add three more: `0079` re-adds the subject-type CHECKs on
  `capability_grants` (`0042`'s table), `governance_memberships` (`0052`'s) and
  `user_drive_grants` (`0054`'s), `0080` adds `agent_runs.user_type`, and `0082` adds
  `api_tokens.user_type` with its CHECK.
- The long-holds runs add six more on `agent_runs`:
  `0083` adds `token_renewed_at` and `0084` adds `proxy_release`, and `0088`
  (`0088_agent_runs_containment_error`) adds `containment_error` and `containment_error_at`;
  `0095` adds `end_tightened_at`, `0096` adds `disk_mib` and `0097` adds the pause columns
  (`paused_at`, `paused_reason`, `active_at`).
- `0089` adds `agent_runs.operator_owned`.
- `0090` adds `api_tokens.minted_by` beside its new `people` table.
- `0092` adds `agent_runs.ended_at`.
- `0094` adds `attach_tickets.via_delegate`/`via_grant` and `agent_runs.created_via`.
- `0106` adds `attach_tickets.authorized_at`/`email` (`0026`'s table).
- `0111` converts `audit_events` (`0001`'s table) to a partitioned table: it adds `recorded_at`, drops the
  identity and the primary key, renames the table and re-creates its triggers.
- `0112` is the
  `CREATE OR REPLACE` of `0047`'s chain function that the partitions need.
- `0114` adds `api_tokens.expires_at` (`0045`'s table).
- `0115` adds `api_tokens.identity_stamped_at` (`0045`'s table), backfilled to `created_at`.
- `0116` adds `governance_units.contact` (`0052`'s table).
- `0117` (`0117_agent_runs_sizing`) adds the dispatch-time sizing columns on `agent_runs` (`runner_kind`, the agent CPU/memory
  request and limit columns, `proxy_cpu_millis` and `proxy_memory_mib`).
- At dispatch, before the sandbox
  is created, each run records the values its driver applied, and a run that predates it reads all NULL.
- `0125` adds `governance_units.parent_id`, `overlay` and `overlay_limits` with five CHECKs (`0052`'s table).
- `0127` (`0127_deprovision_jobs`) adds `people.deactivated_at` (`0090`'s table), beside its new `deprovision_jobs` table.
- `0130` (`0130_audit_chain_head_from_meta`) is a later `CREATE OR REPLACE` of `0047`'s chain function, which
  links each new row to the recorded head.
- `0139` (`0139_runner_delivery`) adds `credential_grants.delivery` (`0001`'s table), beside its new `runners` table.
- `0141` (`0141_run_placement`) adds the placement columns on `agent_runs` (`placement`, `placement_filled`, `runner_id`,
  `evidence_source`).
- `0143` (`0143_provider_connection_changes`) adds a trigger on `secrets` (`0001`'s table), beside its new
  `provider_connection_changes` table.
- `0150` (`0150_runner_action_binding`) adds binding columns to `runner_pending_actions` (`0139`'s table) and is a later
  `CREATE OR REPLACE` of its immutability trigger function.
- `0151` (`0151_runner_revoked_by`) adds `runners.revoked_by` and `runners.revoke_reason` (`0139`'s table).
- `0153` (`0153_run_experience`) adds `agent_runs.experience` (`0141`'s table), the run mode a new client chose at launch.
- `0154` (`0154_run_agent_stopped_at`) adds `agent_runs.agent_stopped_at` (`0001`'s table), the time an outage-kept run's agent was stopped.
- `0155` (`0155_runner_asserted_subjects`) adds asserted-run columns to `runner_pending_actions` (`0139`'s table) and replaces its
  immutability trigger function.
- `0157` (`0157_invitations_service_identities`) replaces the `actor_type` check on `audit_events` (`0001`'s table) so it
  admits `service`, beside its new `person_invitations`, `service_identities` and `api_token_moves` tables.
- `0158` (`0158_runner_pool_limits`) adds `runner_pools.limits` (`0152`'s table), the pool's own limits.
- `0159` (`0159_run_lifetime_cap`) adds `agent_runs.lifetime_cap_at` and `lifetime_cap_source` (`0001`'s table), the latest end the run's pool and `WARDYN_RUN_MAX_AGE` allow, counted from launch, and which of the two bound it; existing runs keep both empty.
- `0160` (`0160_run_pool_binding`) adds the pool binding to `agent_runs`.
- `0161` (`0161_run_human_author`) adds `agent_runs.human_author` (`0001`'s table), the principal accountable for the run at create (not proof that a person was present); existing runs keep it empty.
- `0162` (`0162_run_queue`) widens `agent_runs`' state check with `QUEUED`, adds `agent_runs.admitted_at` and rebuilds its watcher sweep index (`0001`'s table) beside its new `run_queue` table, and re-creates `audit_retention_partitions` (as `0123` does). It and `0157` each validate their check over the whole table under an exclusive lock, so an upgrade from before 0.9.0 with a large `agent_runs` or `audit_events` belongs in a quiet window.
- `0163` (`0163_workspace_image_build`) adds `workspaces.image_build` (`0008`'s table), the image build record.
- `0166` (`0166_run_component_mcp_harnesses`) adds `run_components.mcp_harnesses` (`0137`'s table), the harnesses each MCP component's server was turned on for.
- `0168` (`0168_runner_pool_owner`) adds `runner_pools.owner` and checks on `runner_pools` and `runner_pool_org_defaults` (`0152`'s tables), removes the ownerless user pools made before it, and clears an organisation preference for self-hosted runners.
- `0169` (`0169_user_drive_grants_per_drive`) replaces the unique key on `user_drive_grants` (`0054`'s table) so a subject may hold one grant per drive.
- `0172` (`0172_runner_max_runs`) adds `runners.max_runs` and `runners.machine_name` (`0139`'s table).
- `0173` (`0173_runner_pool_scope`) replaces `runner_pools.hosting_type` with `scope`, renames `runner_pool_members.executor_id` to `remote_runner_id` with a foreign key to its new `remote_runners` table and adds a generated `kind`, keeps one pool and the barrier on `runner_pool_org_defaults` (`0152`'s tables), rewrites each person's `runner_pool_defaults.v1` preference to `runner_pool_default.v2`, and rewrites a held add on `governance_changes` (`0126`'s table); every pool change held for a second human then goes stale and is proposed again.
- `0174` (`0174_runner_limits`) adds the six limit columns (`total_cpu_millis`, `total_memory_mib`, `total_disk_mib`, `run_cpu_millis`, `run_memory_mib`, `run_disk_mib`) to `runners` (`0139`'s table) and to `remote_runners` (`0173`'s table), with `max_runs` on `remote_runners`, and `reserved_cpu_millis`, `reserved_memory_mib` and `reserved_disk_mib` to `agent_runs` (`0001`'s table), backfilled for runs holding a sandbox.
- `0176` (`0176_revocation_order`) adds `seq` to `oidc_session_revocations` (`0049`'s table) and `oidc_session_cuts` (`0128`'s table) and `rev_seq` to `api_tokens` (`0045`'s table), `ssh_public_keys` (`0033`'s table), `attach_tickets` (`0026`'s table) and `delegated_tokens` (`0094`'s table), beside its new `oidc_revocation_seq` sequence, and creates the `oidc_revocation_stamp` and `oidc_revocation_position` functions, which run as the migrator.
- `0177` (`0177_member_drives`) adds `user_drives.owner_subject` and `delete_started_at` (`0054`'s table) and replaces the table's name uniqueness with per-owner indexes and two checks.
- `0180` (`0180_run_recording`) adds `recording` to `runner_pools` and `runner_pool_org_defaults` (`0152`'s tables) and `not_recorded` to `agent_runs` (`0001`'s table).
- `0181` (`0181_runner_org_trust`) adds `owner_kind`, `trust_class`, `trust_set_by`, `trust_set_at` and `registration_token_id` to `runners` (`0139`'s table) and `owner_kind`, `minted_by_kind`, `minted_by_email` and `break_glass` to `runner_registration_tokens` (`0142`'s table), with checks that an org row has no owner and that `org_cluster` is the trust class of an org runner and only of one; existing rows become `person` and `personal`.
- `0183` (`0183_runner_retirements`) adds `runners.retire_capable` (`0139`'s table), `runner_execution_exits.receipt_only` (`0148`'s table) and replaces the `settlement` check on `runner_pending_actions` (`0139`'s table) so it admits `abandoned`, beside its new `runner_output_watermarks` and `runner_retirements` tables. A split migrator and app role install grants the app role `SELECT, INSERT, UPDATE` on both new tables, and on `runner_resident_runs` (`0182_runner_resident_runs`).
- `0184` (`0184_run_runner_trust_class`) adds `runner_trust_class` to `agent_runs`: the trust class a local run's credential plan was admitted at, which a revive holds its runner to; local runs already bound to a runner become `personal`.
- `0185` (`0185_runner_pool_org_default_revision`) adds `runner_pool_org_defaults.revision` (`0152`'s table), which starts at 1 and rises by one on every write of the organisation's runner-pool defaults.
- `0188` (`0188_run_renewed_token_jtis`) adds `token_jti` and `token_prev_jti` to `agent_runs` (`0001`'s table): the ids of the two tokens a run's proxy last held across a renewal, which a revive revokes.
- `0189` (`0189_run_containment_pending`) replaces the `binding` check on `runner_pending_actions` (`0139`'s table) so a `stop_proxy` may carry a node record in place of an outage loss, beside its new `run_containment_pending` and `run_node_records` tables.
- `0191` (`0191_secrets_value_rev`) adds `secrets.value_rev` (`0001`'s table), an identity column every write of a value moves; adding it rewrites `secrets` once under an exclusive lock.
- `0192` (`0192_workspace_name_per_owner`) replaces `workspaces.name`'s deployment-wide uniqueness (`0008`'s table) with one per owner (`owned_by`, `name`); operator-owned workspaces stay unique among themselves.
- `0193` (`0193_approval_last_rejoined_at`) adds `approvals.last_rejoined_at` (`0001`'s table), when a held push or egress request last re-entered the hold on a PENDING row; the console's held reading starts from it.
- `0195` (`0195_agent_runs_local_folder`) adds `local_folder`, `local_folder_seeded_at` and `local_folder_seed_error` to `agent_runs` (`0001`'s table): the folder a run holds its agent for, and that folder's first sync.
- `0196` (`0196_deprovision_event_pin`) adds `audit_event_id` and `audit_event_at` to `deprovision_jobs` (`0127`'s table): the id and time of the audit event an owed row writes, pinned on its first drain and cleared when the row reopens.
- `0197` (`0197_run_inner_walls`) adds `inner_walls` to `agent_runs` (`0001`'s table): the harness's own walls a run launched with, under its policy's `harness_inner_walls`.
- `0198` (`0198_agent_runs_local_folder_status`) adds `local_folder_status` to `agent_runs` (`0001`'s table): the passes a person's folder-only runner made for a run's computer folder, in and back.
- `0199` (`0199_cli_sign_in`) adds `api_tokens.kind` and `api_tokens.cli_session_id` (`0045`'s table), which mark a CLI sign-in's access and admin tokens and tie them to their CLI session, and creates `cli_sessions` and `cli_sign_ins`.
- `0200` (`0200_governance_boundary`) creates `governance_boundary` and adds `agent_runs.break_glass` (`0001`'s table), a constant-default boolean, so no row is rewritten; a split-role install grants the app role `SELECT, INSERT, UPDATE` on `governance_boundary`.
- `0201` (`0201_run_recording_level`) adds `recording_level` to `agent_runs` (`0001`'s table) and replaces its `not_recorded` check (`0180`'s column) to admit `policy_off`: a run's recording level, resolved once at dispatch.
- `0202` (`0202_run_queue_start_at`) adds `start_at` to `run_queue` (`0162`'s table): a scheduled run's start time, before which no promotion judges it; `NULL` for other waiting runs.
- `0203` (`0203_run_harness_task`) adds `task` to `run_harnesses` (`0164`'s table): a harness's own task in a multi-agent background run. Person erasure blanks it; a split-role install that turns `WARDYN_MULTI_AGENT_TASKS` on grants the app role `UPDATE` on `run_harnesses`.
- `0204` (`0204_user_drives_kept_from_run`) adds `kept_from_run` to `user_drives` (`0054`'s table): the run a person's drive was kept from (`keep_work_folder`), NULL on a drive made by hand.
- `0205` (`0205_user_drives_team`) adds `user_drives.team` (`0054`'s table), with a check keeping it off a person's own drive and off `k8s_pvc`, and `user_drive_grants.members_can_write` (`0054`'s table, false by default): a team drive and its allocations' write bit (`storage.user_drive.team_drives`). A write setting `team` on a `k8s_pvc` or member-owned row now fails.
- `0206` (`0206_runner_health`) adds `runner_health`, one row per runner (`0139`'s `runners`): the last offline summary a runner reported, when stored, and its last relay status, each runner-reported and capped.
- `0207` (`0207_governance_units`) renames `governance_profiles` to `governance_units` (`base_profile_id` becomes `parent_id`), `governance_assignments` to `governance_memberships` (`profile_id` becomes `unit_id`) and `agent_runs.governance_profile_id` to `unit_id`, and rewrites the `profile_id` key of each queued run's launch and the kind and JSON keys of each `governance_changes` row. No other row is rewritten; a table rename keeps its grants, so a split-role install needs no grant change. A change proposed before the upgrade reads as stale once: propose it again.
- `0208` (`0208_governance_unit_tree`) makes units a tree under one Default unit (id `00000000-0000-0000-0000-000000000001`, named `Default`, else the first free of `Default (deployment)`, `Default (deployment 2)`, …). Composed units with no base become its children and compose as before. Memberships are keyed `(unit_id, subject_type, subject)`; existing ones are `legacy`, and only a person's first by precedence is a context, so no run's walls change. No table is new: no grant change.
- `0209` (`0209_runner_pending_actions_run_index`) adds the index `runner_pending_actions_run_kind_queued` on `runner_pending_actions` (`0139`'s table), which a run's lease checks read its action history through; the build holds a lock on the table for its duration.
- `0210` (`0210_approval_notifications_purge_index`) adds the partial index `approval_notifications_purge_idx` on `approval_notifications` (`0118`'s table) over its sent, cancelled and dead rows, which the outbox purge reads; the build holds a lock on the table for its duration.
- `0211` (`0211_principal_identity_scim_lookup_indexes`) adds indexes on `principal_identities` (`0113`'s table) over `lower(scim_user_name)`, `lower(scim_external_id)`, `object_id` and `email_lower`, and on `principal_identity_aliases` over `value_lower`, which SCIM user lookups read; the builds hold a lock on each table for their duration.
- `0212` (`0212_principal_lower_indexes`) adds indexes over `lower(principal)` on `principal_identities` (`0113`), `people` (`0090`) and `api_tokens` (`0045`), and over `lower(owned_by)` on `workspaces` (`0008`), which the case-folded name lookup behind a person's erasure and a SCIM group removal reads; the builds hold a lock on each table for their duration.
- `0213` (`0213_approvals_pending_scope_hash_uniq`) replaces the partial unique index `approvals_pending_noncred_uniq` on `approvals` with `approvals_pending_noncred_hash_uniq`, keyed on a sha256 of the requested scope instead of the scope itself so a large scope no longer fails to insert; the build holds a lock on the table for its duration.
- `0214` (`0214_audit_chain_head_lazy`) is a later `CREATE OR REPLACE` of `0130`'s chain function, which reads the newest hashed row from `audit_events` only while no head has been recorded in `audit_partition_meta`, instead of on every insert; it re-creates the audit triggers, which holds a lock on the table briefly.
- `0215` (`0215_agent_runs_runner_ref_index`) adds the partial index `agent_runs_runner_ref_idx` on `agent_runs` over runner runs that still hold a sandbox ref, which the runner retirement producer reads; the build holds a lock on the table for its duration.
- `0216` (`0216_recordings_size_tail`) adds `size_bytes`, `tail` and `stat_updated_at` to `recordings` (`0028`'s table): a cast's byte size and last 8 KiB, which the Recordings list reads instead of decompressing each stored recording; the migration reads every stored recording once to fill them, and holds an exclusive lock on `recordings` until it commits.
- `0217` (`0217_run_machine_kind`) adds `machine_kind` and `vm_machine` to `agent_runs` (`0001`'s table): the kind of sandbox a run asked for (empty for a container) and the virtual machine a Linux VM run started on.
- `0218` (`0218_approval_human_takeover`) admits the approval kind `human_takeover` ("Needs you") in `approvals.kind`'s CHECK and adds `approvals.takeover_holder` and `approvals.handed_back_at` (`0001`'s table): who has control of a run the agent asked a person to take over, and when they handed it back.
- `0222` (`0222_agent_runs_model_allowlists`) adds `model_allowlists` to `agent_runs` (`0001`'s table): the model allowlist each local model provider handed the run's proxy at its latest dispatch.
- `0223` (`0223_governance_boundary_seed`) adds `governance_boundary.seeded_at` and the boundary's one row in `no_limits`, so an upgrade keeps its boundary as it was. Only a fresh install's first boot then moves that row to `hard_limits` with floor `CC1` and nothing listed, which reaches what `no_limits` does, and writes `governance.boundary.seed`.
- `0224` (`0224_approval_rules`) creates `approval_rules`, the security tier's approval rules ([approval-rules.md](operations/approval-rules.md)); a split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `approval_rules`.
- `0225` (`0225_user_drives_second_place`) adds `alt_backend`, `alt_host_root` and `alt_runner_id` to `user_drives` (`0054`'s table; the runner references `runners`): a share's second place, the same share as one person's own runner sees it. All three are NULL on every existing drive, which mounts exactly as before. Before you upgrade: a drive becomes reachable on a person's own runner only once an admin binds it to that runner and the runner's owner runs `wardyn-runnerd setup --drive-root <dir>` covering it; nothing else changes reach.
- `0226` (`0226_governance_change_tree_ops`) admits held-change ops `move` and `promote`; no row or grant changes.
- `0227` (`0227_governance_restrictions`): a split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `governance_restrictions` and `governance_restriction_members`.
- `0228` (`0228_governance_unit_admins`) creates `governance_unit_admins` (the people and IdP groups who administer a unit and the units below it) and adds `locked_knobs` to `governance_units` and `governance_boundary` (a constant-default array, so no row is rewritten); a split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `governance_unit_admins`.
- `0229` (`0229_oidc_session_sids`) creates `oidc_session_sids`, the identity provider's `sid` of each sign-in while `WARDYN_OIDC_FRONTCHANNEL_LOGOUT` is on; a split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `oidc_session_sids`.
- `0231` (`0231_desktop_vm_pause_generation`) adds `pause_generation` to `desktop_vm_sign_ins` (`0230`'s table): the count of a VM run's sign-in pauses, which orders each stop and continue in its guest. A constant default, so no row is rewritten and no grant changes.
- `0234` (`0234_macos_vm_kind`) admits `macos_vm` in `agent_runs.machine_kind`'s CHECK (`0001`'s table) and `run_disk` in `desktop_vm_sign_ins.store`'s CHECK; no row or grant changes.
- `0235` (`0235_run_sandbox_absent_at`) adds `agent_runs.sandbox_absent_at` (`0001`'s table): when a runner first reported a RUNNING run's sandbox absent with no exit code, on connecting or to a status check. A later report that it is still absent, at least 30 seconds on, ends the run lost (`gone`) and `FAILED`. No row or grant changes.
- `0236` (`0236_macos_vm_disks`) creates `macos_vm_disks`, one row per macOS VM run whose runner reported what became of its disk on the Mac; a split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `macos_vm_disks`. It also appends the `ssh` tile to each saved non-empty `finished` row of `ui_run_layouts` (`0037`'s table) that lacks one; no grant changes for that.
- `0237` (`0237_base_image_prewrapped`) admits `prewrapped` in `base_images.kind`'s CHECK (`0031`'s table) and adds the registration check's columns (`check_status`, `check_attempt`, `check_deadline`, `check_reason`, `accepted_arches`, `checked_at`), NULL or empty on every existing row; no row or grant changes.
- `0238` (`0238_run_image_arches`) adds `agent_runs.image_arches` (`0001`'s table): the architectures a run's pre-wrapped image was checked on, which place the run. NULL on every existing row; no grant changes.
- `0239` (`0239_inbound`) adds the restricted `feature` value `inbound` to `capability_restrictions` (so nobody may declare an inbound app until an admin allows it), admits `inbound` in `api_tokens.kind`'s CHECK (`0199`'s column), and adds `caller` and `app` to `attach_tickets` (`0026`'s table), empty on every existing ticket; no row or grant changes.
- `0240` (`0240_run_service`) adds `agent_runs.service` and `agent_runs.service_status` (`0001`'s table): a service run's frozen spec and its last health. NULL on every existing row; no grant changes.
- `0241` (`0241_workloads`) creates `workloads` (a named run request Wardyn keeps running, and the run it started) and `workload_bindings` (a Kubernetes namespace on a runner pool bound to a service identity); a split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on both.
- `0242` (`0242_runner_pool_member_namespace`) adds `runner_pool_members.runs_namespace` (`0152`'s table): the Kubernetes namespace an organization runner serves a pool in, empty (the runner's default) on every existing row; no grant changes.
- `0245` (`0245_run_shape`) adds `agent_runs.shape` (`0001`'s table): the New Run shape a run was set up from, empty on every existing row; no grant changes.
- `0247` (`0247_sources_runner_id`) adds `sources.runner_id` (`0031`'s table): the runner a library folder is bound to, part of its identity, NULL on every existing row; no grant changes.
- `0248` (`0248_wall_presets`) creates `wall_presets` (named walls kept for a person, a group or the organisation) and adds `agent_runs.wall_preset` (`0001`'s table): the frozen copy of the wall preset a run was launched with, NULL on every existing row. A split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `wall_presets`.
- `0249` (`0249_run_image_input`) adds `agent_runs.image_input` (`0001`'s table): the image ref a run's create held to the digest rule, which a revive checks again. NULL on every existing row; no grant changes.
- `0250` (`0250_kept_machines`) creates `kept_machines`: a person's macOS guest disk, kept on their own Mac between runs. A split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `kept_machines`.
- `0251` (`0251_agent_runs_agent_cast_owed`) adds `agent_runs.agent_cast_owed_at` (`0001`'s table) and a partial index on it: a macOS VM task run's agent output recording still owed, NULL on every existing row; no grant changes.
- `0252` (`0252_provider_change_clears_on_oidc`) is a later `CREATE OR REPLACE` of `0143`'s `clear_provider_connection_change` trigger function, so an endpoint sign-in's `-oidc` part clears the owner's provider change history too; no table, row or grant changes.
- `0253` (`0253_agent_runs_kept_machine_id`) adds `agent_runs.kept_machine_id` and `agent_runs.kept_machine_mode` (`0001`'s table): the kept machine a macOS VM run kept or resumed and how, with no foreign key so the run's page can say the machine was deleted. It also adds `kept_machines.reset_run_id` and `kept_machines.reset_unconfirmed` (`0250`'s table): a fresh start its Mac has not confirmed, and an earlier one a later attempt replaced. NULL or false on every existing row; no grant changes.
- `0254` (`0254_agent_runs_correlation_id`) adds `agent_runs.correlation_id` (`0001`'s table): the caller's own reference for a run, empty on every existing row; no grant changes.
- `0255` (`0255_agent_runs_allowed_models`) adds `allowed_models` to `agent_runs` (`0001`'s table): the governed allowed-models list the run was dispatched under and the profile that set it, replayed on revive and never changed by a later profile edit; NULL when no list binds the run.
- `0256` (`0256_agent_runs_policy_digest`) adds `agent_runs.policy_digest` (`0001`'s table): the SHA-256 of the run's effective policy, written at dispatch; empty on every existing row; no grant changes.
- `0257` (`0257_delegation_actor`) adds `delegated_tokens.actor_sub` and `actor_iss` (`0094`'s table, empty on every existing row), `agent_runs.created_via_actor` (`0001`'s table) and `attach_tickets.via_actor` (`0026`'s table), both NULL on every existing row: the agent a portal named as acting for the person; no grant changes.
- `0258` (`0258_run_create_keys`) creates `run_create_keys`: one row per `POST /api/v1/runs` `Idempotency-Key`, kept 24 hours. A split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `run_create_keys`.
- `0259` (`0259_audit_checkpoints`) creates the append-only `audit_checkpoints` table; a split-role install grants `INSERT, SELECT` on it to each role that may call `audit_append`, and nothing else.
- `0260` (`0260_delegate_cut_in_flight`) adds `delegates.cut_in_flight_at` (`0094`'s table): when a portal's revoke also cut the gateway access of the runs it launched; NULL on every existing row; no grant changes.
- `0261` (`0261_groundtruth_sensors`) creates `groundtruth_sensors`: each ground-truth sensor's latest heartbeat, one row per Kubernetes node (`''` for the Compose sensor), which `/healthz` reads to judge every node. A split-role install grants the app role `SELECT, INSERT, UPDATE` on `groundtruth_sensors`.
- `0262` (`0262_agent_runs_image_admission`) adds `agent_runs.image_admission` (`0001`'s table): the image admission verdict a run's create recorded for its member image; NULL on every existing row; no grant changes.
- `0263` (`0263_agent_runs_policy_generations`) adds `agent_runs.policy_generations` (`0001`'s table): the run's policy generations, one per revive after dispatch's, each with its digest and its proxy's run token ids; `[]` on every existing row; no grant changes.
- `0264` (`0264_run_model_usage`) creates `run_model_usage`: one row per metered model call, keyed by the call id the proxy made (a retry or a replay stores it once), with the provider-reported token counts, the call's state and reason; rows go with their run. A split-role install grants the app role `SELECT, INSERT` on `run_model_usage`.
- `0265` (`0265_governance_unit_deciders`) creates `governance_unit_deciders`: one row per unit that has deciders rules of its own, holding the rules as one JSON list; a unit with no row is governed by the nearest ancestor that has one; a row goes with its unit. A split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `governance_unit_deciders`.
- `0266` (`0266_governance_envelopes`) creates `governance_envelopes`: one row per platform envelope, the unit that is a platform's root and the IdP groups the security tier approved for it; a row goes with its unit. A split-role install grants the app role `SELECT, INSERT, UPDATE, DELETE` on `governance_envelopes`.
- `0267` (`0267_governance_change_note`) adds `governance_changes.note_reason` and `governance_changes.note_ticket` (`0126`'s table): the proposer's note on a held change, why it is wanted and an optional ticket reference, empty on every existing row; no grant changes.
- `0268` (`0268_delegate_run_in_under`) adds `delegates.run_in_under` (`0094`'s table): the governance unit a portal is pinned to, NULL (unpinned) on every existing row; no grant changes.
- `0269` (`0269_agent_runs_unit_idx`) creates the partial index `agent_runs_unit_idx` on `agent_runs (unit_id)` where `unit_id` is not NULL; no grant changes. It builds without `CONCURRENTLY`, so writes to `agent_runs` wait while it builds.
- `0270` (`0270_approvals_decision_basis`) adds `approvals.decision_basis` and `approvals.decision_rule_unit` (`0001`'s table): how a decision under a unit's deciders rule was made and whose rule it was, NULL on every existing row; no grant changes.
- `0271` (`0271_approval_file_review`) replaces `approvals_kind_check` (`0001`'s table) to admit `file_download` and adds a partial unique index that keeps one pending review of a file per run; no row or grant change.
- `0272` (`0272_context_pins`) adds `components.owning_unit_id` (a foreign key to `governance_units`, restrict on delete; organisation rows only) and `workspaces.owning_unit_strict` (default false; true needs a pin). No grant change.
- `0273` (`0273_governance_elevation`) adds `governance_memberships.expires_at` (with a partial index on it) and widens `agent_runs_lifetime_cap_source_check` (`0001`'s table) to admit `elevation`; no row or grant change.
- `0274` (`0274_attach_ticket_credential`) adds two nullable columns to `attach_tickets` (`0026`'s table) and deletes dead CLI access-token rows; no grant change. Tickets and relay cookies issued before the upgrade carry no credential and keep the old behaviour until they expire.
- `0275` (`0275_run_proxy_starts`) creates `run_proxy_starts`, one row per proxy start and its policy readback (the start's generation, run token id, mode, the two config hashes, state, deadline and whether a failed start's proxy stop was confirmed), and adds the nullable `proxy_addr` to `agent_runs` (`0001`'s table): the address the run's agent reaches its proxy on; no row or grant change.
- `0276` (`0276_agent_runs_forced_stop`) adds the nullable `agent_runs.forced_stop_at` (`0001`'s table), set when a kept run's end is taken without its lock, with a partial index on it where it is set. It is cleared in exactly four cases: the sandbox stop is confirmed; the sandbox is kept with its proxy stopped for its computer folder's pass back; its ref is already empty; or its runner is gone (revoked or deleted), when one `sandbox.sweep` failure row says the stop was not confirmed. In every case it clears only once the run's credential revoke has also succeeded. An offline runner keeps the mark; no row or grant change. Going back to an earlier release needs a database restore, as after any migration.
- `0277` (`0277_agent_runs_end_marks`) adds two nullable columns to `agent_runs` (`0001`'s table): `fenced_at`, set once an ended run's agent is cut off every network, and `revoke_owed_at`, set while a run's access revoke has started and not yet succeeded. It adds four partial indexes for the background loops that read those runs; no row or grant change. Going back to an earlier release needs a database restore, as after any migration.
- `0278` (`0278_run_proxy_starts_in_place`) adds `run_proxy_starts.in_place` (`0275`'s table; a boolean, default false), set on a start a live egress edit applies by narrowing the run's running proxy. A failed start's end hint reads it, whichever path stops the start; no row or grant change. Going back to an earlier release needs a database restore, as after any migration.
- `0279` (`0279_agent_runs_tasks_erased`) adds the nullable `agent_runs.tasks_erased_at` (`0001`'s table), set by a person's run tasks erasure on their runs still waiting in a queue or promoted from one, so that none goes back to its queue with the erased text. No row or grant change. Going back to an earlier release needs a database restore, as after any migration.
- `0280` (`0280_workload_run_end_binding_reason`) admits `workload_binding_deleted` in `workload_run_ends.reason`'s CHECK (`0244`'s table): a custom resource's run whose namespace binding was deleted while it started is owed its end with that reason. No row or grant change. Going back to an earlier release needs a database restore, as after any migration.
- `0281` (`0281_insert_stamps`) adds the nullable `inserted_at` to `agent_runs` (`0001`'s table), `api_tokens` (`0045`'s table) and `ssh_public_keys` (`0033`'s table), set only by its default, the database's clock at insert; a SCIM suspension compares it with its own deactivation. Existing rows keep it empty and count as older; no row is rewritten and no grant changes. Going back to an earlier release needs a database restore, as after any migration.
- `0282` (`0282_groundtruth_sensors_evidence`) adds the nullable `groundtruth_sensors.evidence_at` (`0261`'s table): when a node's kernel event counts last rose on a heartbeat at most 15 minutes after the one before. `/healthz` reads a sensor as `healthy` only while it is recent. It is NULL on every existing row, so each sensor reads `idle` until its counts next rise; no grant changes.
- `0283` (`0283_principal_identity_unbinds`) creates `principal_identity_unbinds`: per identity unbind, the principal it released (cleared by that person's audit personal fields erasure, never written for one already erased) and the database time. Audit reads under `WARDYN_AUDIT_SEAL=full` use it to name rows written before an unbind. No existing row changes; split-role installs grant `SELECT, INSERT, UPDATE` on it. Going back to an earlier release needs a database restore, as after any migration.
- `0284` (`0284_base_images_identity_digest`) replaces `base_images_identity_idx` (`0031`'s table) with `base_images_identity_digest_idx`, which keys a catalogue image's identity on a sha256 of its steps rather than the steps themselves, so the index no longer limits how long the steps can be; no row or grant change.
- `0285` (`0285_audit_functions_search_path`) sets the `search_path` of the twelve functions Wardyn ships that run as their owner or set one of their own, `0176`'s two revocation functions among them, to `pg_catalog, pg_temp`, so none of them searches the install's schema, where a role with `CREATE` could add a function they would call. It re-creates the two `0176` functions (`CREATE OR REPLACE`) and alters the rest, each only where the migrator owns it. Any other function, and any of the twelve the migrator does not own, is left as it is, and the boot check reads it as before; no table, row or grant change. A function of your own that a trigger on `audit_events` or its bookkeeping tables runs, and that sets no `search_path`, now runs with this one, so it must name its objects with their schema.
- `0286` (`0286_run_teardown_holds`) creates `run_teardown_holds`, one row per run whose runner reported, on a state page, a kill or end it refused because it could not see the sandbox stop: the kind, when the runner began holding it and, once the runner reports it finished, when. Only that report clears it. A split-role install grants the app role `SELECT, INSERT, UPDATE` on `run_teardown_holds`. Going back to an earlier release needs a database restore, as after any migration.
- `0287` (`0287_ado_signin_ends_erased_at`) adds the nullable `ado_signin_ends.erased_at` (`0129`'s table): when an erase of the person's credentials last ended their Azure DevOps sign-in; a disconnect leaves it. The run token sweep deletes their refused token rows created before it once past their valid_to, and also any refused token row whose revoke an erase recorded. A row whose last end was an erase takes that end's time; others stay NULL. No grant changes.
- `0288` (`0288_mcp_call_sends`) creates `mcp_call_sends`: one row per MCP call a run proxy sent under an operation key, written before the call is sent. It holds the run's owner, the key's scope (the run's correlation ID, else the run), the key, the approval and run it was sent under, the call's hash, the database's time of the send and, once the proxy reports it, when the server answered. A row stands for its key for 24 hours from that time, and the key's next send after that overwrites it. Erasing a person's run tasks overwrites the rows of their runs. No row is deleted. A split-role install grants the app role `SELECT, INSERT, UPDATE` on `mcp_call_sends`. Going back to an earlier release needs a database restore, as after any migration.
- `0289` (`0289_workload_policy_pin`) adds `workloads.policy_pin` (`0241`'s table), not null, default empty: the launch policy digest every launch of the workload must resolve to, empty for none. Only `PUT` and `DELETE /workloads/{name}/policy-pin` write it. No grant changes.
- `0290` (`0290_principal_groups`) creates `principal_groups`: a row for each person's last SSO sign-in to Wardyn and for their last token exchange through each portal, with the email, groups and partial-groups flag it carried. Each row also keeps when it was issued (`issued_at`): for a portal exchange, when its token was issued; for an SSO sign-in, the database's time of the sign-in. A token issued before the row's does not replace it, so an older token that is still valid cannot put back a group a newer one dropped. Rows the migration fills have none. A row is written before its session or delegated token is issued, and a sign-in or exchange whose row cannot be written is refused. A SCIM removal of a person from a group takes that group's `externalId` out of every row of the person the SCIM user is bound to; only a sign-in or an exchange adds one. The migration fills the sign-in rows from `key_domain_login_groups` (`0121`'s table) and the email of each person's most recent identity row. That email is the identity row's lowercased form, so until the person signs in again, a `user` grant or deny that names a non-ASCII email in other than lower case does not match a filled row. Erasing a person's credentials, or purging them, deletes their rows. The migration also grants `SELECT, INSERT, UPDATE, DELETE` on `principal_groups` to every role that was granted `DELETE` on `key_domain_login_groups`, other than that table's owner. A split-role install whose app role is neither one of those roles nor a member of one, and does not pick up new tables through step 4's `ALTER DEFAULT PRIVILEGES`, grants it the same by hand. Until it does, every SSO sign-in and portal token exchange is refused, and so are a SCIM removal from a group and erasing a person's credentials or purging them. A running run that a person owns and that carries a component then gets no credential, no gateway token for an organisation MCP server and no gateway client certificate (`503`). Going back to an earlier release needs a database restore, as after any migration.
- `0291` (`0291_runner_event_refusal_windows`) creates `runner_event_refusal_windows`: each runner's current window of `runner.event.refuse` rows (its start, the rows it wrote and the refusals it suppressed), so the bound holds across replicas and restarts. The next window overwrites the row; a row goes with its runner. The migration grants `SELECT, INSERT, UPDATE` on it to every role granted `UPDATE` on `runner_spool_cursors`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then no refusal is recorded, and a runner resends each event the organisation refuses.
- `0292` (`0292_agent_runs_data_out`) adds the nullable `agent_runs.data_out` (`0001`'s table): the run's `data_out` rule, written at dispatch and kept when audit retention removes the run's policy records. Existing runs are filled from the policy records retention has kept, except a run at policy generation 2 or later whose current generation's record is missing: it is left NULL and its rule reads as unreadable. Any other run with none left is set to `blocked` if it predates the newest record retention removed, plus a day, and is not queued, pending or starting with no sandbox. No grant changes.
- `0293` (`0293_run_support_grants`) creates `run_support_grants`: each request by a super admin to help inside another person's running run, with the owner's answer, the doors and minutes the owner allowed, and when and why the grant ended. It adds `support_grant` and `support_expires` to `attach_tickets` (`0026`'s table) and `support` to `run_attach_leases` (`0129`'s), and runs `CREATE OR REPLACE FUNCTION run_support_grants_end_with_run()` for a trigger on `agent_runs` (`0001`'s table) that ends a run's open grant in the statement that stops the run or marks it lost. The function runs as the migrator, so a run write never fails for want of this table's grant. The migration grants `SELECT, INSERT, UPDATE, DELETE` on the table to every role granted `DELETE` on `run_attach_leases`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then no support request or answer is recorded, approval decisions are refused (the server cannot tell whether the person deciding helped in the run), and a person's erasure fails. The run watcher's sweep (which needs `SELECT` and `UPDATE`) and its list of live grants skip a role without `SELECT` on the table; erasing a person's run tasks needs `SELECT`, and `UPDATE` when a grant still holds a reason or an email.
- `0294` (`0294_portal_issuer`) adds the issuer-portal columns to `delegates` (`0094`'s table; `issuer` is empty on every existing row, which is a console portal as before) and the portal person's columns to `principal_identities` (`0113`'s table). It creates `portal_issuers`, `console_issuers`, `portal_grants` and `portal_person_portals`, and `CREATE FUNCTION principal_identities_portal_lifecycle()` for a trigger on `principal_identities` that refuses a portal person's deactivation deadline, reactivation or purge unless the transaction set the marker `wardyn.portal_lifecycle`, as the portal's own store writes do, whatever binary sends the SQL. The trigger checks that marker, not who writes: any SQL session can set it. The migration refuses to run, naming the count, while a `delegates` row with no issuer has an empty `scope_group`: set a group on each, or revoke the portal and delete the row, then upgrade. The migration grants `SELECT, INSERT` on `console_issuers`, and `SELECT, INSERT, UPDATE, DELETE` on the other three, to every role granted `UPDATE` on `delegates`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then a server with console sign-in configured does not start, because at boot it reads `portal_issuers` and records its console issuer in `console_issuers`.
- `0295` (`0295_provider_service_grant`) creates `provider_service_grant_status`: each server's last token request outcome for a provider's service grant. The migration grants `SELECT, INSERT, UPDATE, DELETE` on it to every role granted `UPDATE` on `delegates`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then no service grant's token request outcome is recorded.
- `0297` (`0297_portal_team_drives`) lets `user_drive_grants` (`0054`'s table, whose subject-type check `0079` last replaced) hold a `portal` allocation: a team drive given to an issuer portal, named by the portal's id in canonical lowercase form, with no directory name. It adds `agent_runs.portal_drives` (`0001`'s table), not null, default false, marking a run that mounted a portal's drive, and a check that such a run names the portal that created it, applied to new and changed rows only. Existing rows are unchanged. It creates no table, so no grant changes.
- `0298` (`0298_deprovision_event_payload`) adds four nullable columns to `deprovision_jobs` (`0127`'s table) for a portal person's suspension and purge: `audit_event_payload`, the actor and data of the audit event a step's first attempt pinned beside `0196`'s id and time, held sealed under a person's audit key so erasing the key erases it, and cleared when the step finishes; and `kill_claimed_at`, `kill_claim_id` and `kill_from`, the claim on one run's kill and the state it was killed from. No grant changes.
- `0300` (`0300_agent_runs_end_time_idx`) adds `agent_runs_end_time_idx` on `agent_runs` (`0001`'s table): the end time the Runs board orders and windows ended runs by, then `id`. It is built without `CONCURRENTLY`, so writes to `agent_runs` wait while it builds. On a large table, run `CREATE INDEX CONCURRENTLY IF NOT EXISTS agent_runs_end_time_idx ON agent_runs ((CASE WHEN lost_reason = 'ended' THEN lost_at ELSE ended_at END) DESC, id DESC);` before you upgrade, and the migration finds it built. No grant changes. If that build fails, drop the index and run it again.
- `0301` (`0301_run_lost_cut`) adds `agent_runs.lost_gen` (not null, default 0) and the nullable `agent_runs.lost_cut_gen` (`0001`'s table): how many times a run was marked lost, and the mark whose network cut the server has not yet seen confirmed. A run already kept lost when it runs starts at generation 1 with its cut pending, so its copy-out door opens only after the next confirmed stop. No grant changes.
- `0400` (`0400_governance_change_approvals`) adds `required_approvals` and `require_security` to `governance_changes` (`0126`'s table) and the nullable `roles` to `principal_groups`, and creates `governance_change_approvals` (each person's approval of a held change) and `governance_approval_counts` (a kind's own count). The migration grants `SELECT, INSERT, UPDATE, DELETE` on both new tables to every role granted `UPDATE` on `governance_changes`, other than that table's owner.
- `0401` (`0401_assistant_sessions`) creates `assistant_sessions`, a row for each assistant session with the person it acts as, its target, provider and model, state and draft, and `assistant_session_events`, its transcript. Both are granted to the roles that write `run_attach_leases`.
- `0402` (`0402_attach_ticket_purpose`) adds `attach_tickets.purpose` (not null, default empty) and the nullable `attach_tickets.ports` (`0026`'s table): the one door a ticket opens, and the ports a forwarding ticket may reach. No grant changes.
- `0403` (`0403_outage_windows`) creates `cp_heartbeat`, the row each replica beats every 10 seconds, and `outage_windows`, the recorded outage windows. The migration grants `SELECT, INSERT, UPDATE` on `cp_heartbeat` and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows` to every role granted `UPDATE` on `agent_runs`, other than that table's owner. The window id is an identity column, so no sequence grant is needed. A split-role install whose app role is not one of those roles, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand. Until then the server records no outage window and logs a warning, and refuses a remote runner's fresh session when the runner connects; a session that resumes in its window with no actions pending skips that write and stays up.
- `0404` (`0404_runner_device_cert`) adds the nullable `runners.device_cert` and `runners.device_cert_reported_at` (`0139`'s table): the device certificate a runner last reported, and when. Existing rows stay NULL. No grant changes.
- `0405` (`0405_agent_rules`) creates `agent_rules`: one row per agent harness holding the organisation's walls spec and optional inner walls for it, with a version. The migration grants `SELECT, INSERT, UPDATE, DELETE` on it to every role that was granted `UPDATE` on `delegates`, other than that table's owner; an app role outside those needs the same grant by hand on a split-role install. Without it a run that includes a harness is refused.
- `0406` (`0406_identity_token_bindings`) creates `identity_token_bindings`: the subject, sponsor and operator flag of each run token the spire identity provider mints, keyed by the token's digest. Every mint and revoke deletes up to 1000 rows past their token's lapse, and erasing a person deletes the rows that name them. It grants `SELECT, INSERT, DELETE` to every role that holds `DELETE` on `run_attach_leases`, other than its owner.
- `0407` (`0407_member_team_drives`) adds `user_drives.team_unit_id` (a unit, set NULL when the unit is deleted) and `user_drives.team_members_can_write` (false by default), and widens 0205's team check to a person's own Docker volume drive. Existing rows are unchanged.
- `0408` (`0408_mac_disk_holds`) creates `mac_disk_holds`: the run last dispatched with each person's disk drive, so create and Review refuse a drive another unfinished run holds. It grants `SELECT, INSERT, UPDATE` on it to the roles that hold `UPDATE` on `user_drives`.
- `0409` (`0409_inbound_federation`) creates `inbound_federation`, one row that starts off; `inbound_trusts`, one per trust, each naming its service identity (`0157`'s table) and where its sponsor last confirmed it; and `inbound_trust_tokens`, which links each exchanged token (`api_tokens`) to its trust and is deleted with either. It grants the roles that hold `UPDATE` on `api_tokens` `SELECT, UPDATE` on `inbound_federation`, `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` and `SELECT, INSERT` on `inbound_trust_tokens`.
- `0410` (`0410_audit_hash_v2`) adds `hash_format`, `hash_salt` and `claim_salt` to `audit_events` (`0001`'s table), and replaces `audit_append`, which `0111` last created, so a new row takes format 2 and its own salt; it also creates `audit_row_hash_v2` and `audit_row_hash_any`, and replaces the chain function (`0214` last created it) so a row is hashed by its format from this migration on. The ten arguments of `audit_append` and its grants do not change. The verify sweep, the checkpoint signer and device ingest, which run as the app role, now call `audit_row_hash_any`, so that role needs `EXECUTE` on it and on `audit_row_hash_v2`; it has it from the default function privileges in step 4, and an install that removed those must grant it by hand.
- `0411` (`0411_run_history_tombstones`) creates `run_history_tombstones`: one row per run the run-history retention sweep deleted, keeping its unit for unit admins' audit view and its id for the device audit check. It also keeps the run's creator until erasing that person deletes the run's recordings, then blanks it on the tombstones that exist then. It grants `SELECT, INSERT, UPDATE` on it to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0412` (`0412_audit_chain_v2`) holds the same chain function body as `0410` and creates its trigger on `audit_events` again. It holds the trigger text so that it sorts last among the files the boot replay reads. No grant changes.
- `0413` (`0413_run_previews`) creates `run_previews`: each preview link of a port on a run, its visibility (`private`, `org` or `public`), the hash of a public link, its expiry and when and by whom it was revoked; it is deleted with its run. It grants `SELECT, INSERT, UPDATE, DELETE` on it to every role granted `DELETE` on `run_attach_leases`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants `run_previews` by hand.
- `0414` (`0414_org_sites`) creates `org_sites`, `org_site_pools` and `org_site_drives`: an organisation's sites, the runner pools assigned to each, and the drives assigned to each. It grants `SELECT, INSERT, UPDATE, DELETE` on all three to every role granted `UPDATE` on `runner_pools`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants the three tables by hand.
- `0415` (`0415_run_site`) adds the nullable `agent_runs.site_id` (`0001`'s table): the site whose pool a run was placed in, a reference to `org_sites`, which `0414_org_sites` creates. It also admits `site_default` in `agent_runs.runner_pool_selection`'s CHECK. Existing rows keep no site. No grant changes for the column; `0414_org_sites` grants its own tables. Going back to an earlier release needs a database restore, as after any migration.
- `0416` (`0416_machine_snapshots`) creates `machine_snapshots` (a Linux VM snapshot, its state, owner and image), `machine_snapshot_holds` (the runs that hold one), `run_fork_sources` (the snapshot or run a forked run came from) and `run_dispatch_secret_facts` (whether a run's Bedrock and git credentials were resident at dispatch). It first takes back every grant on the last three but their owner's, then grants `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT` on `run_fork_sources` and `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts` to every role granted `DELETE` on `run_attach_leases`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, grants the last three tables by hand with the verbs above, since step 4's `ALTER DEFAULT PRIVILEGES` no longer covers them; `machine_snapshots` keeps its default grants, so grant it only if they are missing.
- `0417` (`0417_run_containers`) creates `run_containers`: the extra run containers (one to four) of a run, deleted with it. It grants `SELECT, INSERT, UPDATE, DELETE` on it to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants `run_containers` by hand.
- `0418` (`0418_drive_reclaim_fence`) creates `drive_reclaims`, the reclaim fence on one storage object of an organisation's drive (while a row exists no run attaches the object), and `drive_object_holds`, each run dispatched with a Docker volume or a provisioned claim. The migration grants `SELECT, INSERT, UPDATE, DELETE` on `drive_reclaims` and `SELECT, INSERT` on `drive_object_holds` to every role granted `UPDATE` on `user_drives`, other than that table's owner. A split-role install whose app role is not one of those roles, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- `0419` (`0419_sweeper_families`) creates `sweeper_families`: one row for each sweep family (runs, credentials, audit and records) with its fencing epoch and the replica that leads it. The migration grants `SELECT, UPDATE` on it to every role granted `UPDATE` on `sweeper_leader`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then no replica leads the sweeps that run once.
- `0420` (`0420_run_schedules`) creates `run_schedules`; alters no table; grants `SELECT, INSERT, UPDATE, DELETE` to every role granted `UPDATE` on `run_queue`, other than its owner.
- `0421` (`0421_run_outage_terms`) creates `run_outage_terms`: each run's outage terms (the allowance in seconds, strict, and whether a long outage ends it when unattended), written once at dispatch and removed with the run. The migration grants `SELECT, INSERT` on it to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those roles, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand. Until then a run whose terms are not the default ones is refused at start, a default run starts with a warning in the log, and a run on a connected runner cannot be leased: it does not start, or it stops when its current lease runs out.
- `0422` (`0422_run_clone_status`) creates `run_clone_status`, one row per run, deleted with the run; alters no table; grants `SELECT, INSERT, UPDATE, DELETE` to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0423` (`0423_agent_runs_local_folder_walls`) adds the nullable `agent_runs.local_folder_walls` (`0001`'s table): a run's walls for folders from a person's computer, written at dispatch and kept when audit retention removes the run's policy records. NULL is no walls; existing runs stay NULL.
- `0424` (`0424_run_outage_proxy_pauses`) adds `run_outage_terms.proxy_pauses` (not null, default false; `0421`'s table): whether the run's active proxy pauses at its allowance and asks to recover, written on each proxy start. It grants `UPDATE` on that column to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants the column by hand.
- `0425` (`0425_revocation_outage`) creates `run_github_token_seals` (each GitHub token a run held, sealed, with the time its revocation is due and how it ended) and `run_local_containment` (a containment a runner reported for a run). It grants `SELECT, INSERT, UPDATE, DELETE` on the first and `SELECT, INSERT` on the second to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants both tables by hand.
- `0426` (`0426_run_moves`) creates `run_moves` (each move of a run between placements, its state and what it still owes), `run_placements` (every placement a run has had) and `run_sandbox_specs` (a run's sealed sandbox spec). It first takes back every grant on the three but their owner's, then grants `SELECT, INSERT, UPDATE` on `run_moves`, `SELECT, INSERT` on `run_placements` and `SELECT, INSERT, DELETE` on `run_sandbox_specs` to every role granted `DELETE` on `run_attach_leases`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, grants the three tables by hand, since step 4's `ALTER DEFAULT PRIVILEGES` no longer covers these tables.
- `0427` (`0427_windows_licences`) creates `windows_licence_pools`, `windows_licence_holders`, `windows_images` and `windows_licence_leases` for Windows VM sandboxes. Each lease names its run in `agent_runs` (`0001`'s table), and a run that holds a lease cannot be deleted. The migration first takes back every grant on `windows_licence_leases` but its owner's, one from step 4's `ALTER DEFAULT PRIVILEGES` included. It then grants `SELECT, INSERT, UPDATE, DELETE` on the first three, and `SELECT` only on `windows_licence_leases`, to every role granted `DELETE` on `run_attach_leases`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, grants it by hand, since step 4 covers only the first three.
- `0428` (`0428_windows_vm_kind`) drops and re-adds the CHECK on `agent_runs.machine_kind` (`0001`'s table) to admit `windows_vm`. It runs `CREATE OR REPLACE FUNCTION` for three triggers on `agent_runs`. One takes a Windows licence seat in the statement that inserts a `windows_vm` run, and refuses the run unless site config turns Windows VMs on. One frees the seat when the run ends. One refuses an update that changes such a run's kind, creator or image, or brings an ended one back. The functions run as the migrator, so the app role never writes a seat. No grant changes.
- `0429` (`0429_run_mcp_sandboxes`) creates `run_mcp_sandboxes`: one row per MCP server of a run that starts from a command, which runs in a sandbox of its own. It holds the server's state, the cause of its last stop, its restart window, its policy digest, the CPU and memory it holds, its proxy's sealed config, its relay address and the SHA-256 of its relay token (never the token), and the jti of its proxy's control-plane token. A run's rows are deleted with the run. The migration grants `SELECT, INSERT, UPDATE, DELETE` on it to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then no run with an MCP server that starts from a command can start.
- `0430` (`0430_governance_change_drafted_with`) adds the nullable `governance_changes.drafted_with_session` (`0126`'s table): the assistant session a held change was drafted in. It has no foreign key, because a session's events are swept and its person's fields blanked, and the change must outlive both. It also adds the index `assistant_sessions_draft_lookup` on `assistant_sessions (principal, purpose, target_kind, target_key)` (`0401`'s table), which the server's draft match reads. Additive and idempotent.
- `0439` (`0439_runner_walls`) creates `runner_walls`: one walls document per registered runner (`runners`, `0139`'s table), with a version and who last wrote it. The migration grants `SELECT, INSERT, UPDATE, DELETE` on it to every role that was granted `UPDATE` on `runners`, other than that table's owner; an app role outside those needs the same grant by hand on a split-role install. Without it saving or reading a runner's walls fails.
- `0431` (`0431_run_lost_cut`) adds `agent_runs.lost_gen` (not null, default 0) and the nullable `agent_runs.lost_cut_gen` (`0001`'s table): how many times a run was marked lost, and the mark whose network cut the server has not yet seen confirmed. A run already kept lost when it runs starts at generation 1 with its cut pending, so its copy-out door opens only after the next confirmed stop. No grant changes.
- `0432` (`0432_run_retention_receipts`) creates `run_retention_receipts`, one row holding the count of runs the run-history retention sweep deleted and has not yet written an audit row for; alters no table; grants `SELECT, INSERT, UPDATE` on it to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0433` (`0433_drive_reclaim_unknown_holders`) lists by id every run live when it ran; no drive reclaim is allowed while one lives. Run the upgrade with the old wardynd stopped. It first takes back every grant on the table but its owner's, step 4's `ALTER DEFAULT PRIVILEGES` included, so the app role cannot delete a row. It then grants `SELECT` only, to every role granted `UPDATE` on `user_drives`, other than that table's owner. An app role not among them, nor a member of one, grants it `SELECT` by hand; until then every reclaim is refused.
- `0434` (`0434_agent_runs_tasks_erased_idx`) creates the partial index `agent_runs_tasks_erased_idx` on `agent_runs` (`0001`'s table) for the runs an erasure marked, which the scheduled-run sweep reads each tick; alters no table.
- `0435` (`0435_audit_events_run_event_idx`) creates the index `audit_events_run_event_idx` on `audit_events` (`0111`'s table) over `(run_id, id, recorded_at)`. It is a plain `CREATE INDEX`, since a migration runs in one transaction, which refuses `CONCURRENTLY`: **audit writes wait while it builds**, longer on a bigger table. Reads are not blocked. No column, row or grant changes. `audit_events` is partitioned, so the index cannot be built `CONCURRENTLY` ahead of the upgrade either: on a large audit history, upgrade in a maintenance window with `WARDYN_MIGRATE_TIMEOUT` (five minutes by default) raised above the time every pending migration takes together (one bound covers them all), or boot fails closed when they outlast it.
- `0437` (`0437_service_identity_sponsor_cap`) adds `service_identities.sponsor_cap` (not null, default false; `0157`'s table): whether a service identity's requests are capped by its sponsor's access. It is off for every existing identity, so nothing changes until an admin turns it on. No grant; additive and idempotent.
- `0438` (`0438_principal_groups_email_verified`) adds the nullable `principal_groups.email_verified_at` (`0290`'s table): the time of the sign-in that proved a verified email. It also creates the function `principal_groups_clear_stale_email_proof()` and a `BEFORE UPDATE` trigger on `principal_groups` that clears that time on any update that does not set a new one. Existing rows stay NULL, so no sign-in from before the upgrade counts as proof. If sign-in requires a verified email or limits sign-in to listed email domains, each sponsor of a service identity with `sponsor_cap` must sign in once after the upgrade before that identity's requests pass, and again after a sign-in recorded by an older replica during a rollback. No grant; idempotent.
- `0440` (`0440_run_gpu`) adds `agent_runs.gpu` (`0001`'s table) and the restricted `feature` value `gpu` to `capability_restrictions`.
- `0444` (`0444_pending_identity_revokes`) creates `pending_identity_revokes`: a run identity an assistant start owes a revoke, written before the mint and kept until its run row is stored or a revoke succeeds, with no link to `agent_runs`; alters no table; grants `SELECT, INSERT, UPDATE, DELETE` to every role granted `DELETE` on `run_attach_leases`, other than its owner.
- `0445` (`0445_governance_unit_egress_candidates`) creates `governance_unit_egress_candidates`: a unit's candidate egress allowlist (`governance_units`, `0208`'s table), one row per unit, deleted with the unit, with its revision and who last set it. The migration grants `SELECT, INSERT, UPDATE, DELETE` on it to every role that was granted `UPDATE` on `governance_units`, other than that table's owner; an app role outside those needs the same grant by hand on a split-role install. Without it setting, clearing and reading a candidate fails, and so does starting any run. `set_by` is not in the person-erasure scope, as `governance_units.created_by` is not: an erasure leaves the name of the person who last set a candidate.
- `0446` (`0446_governance_domain_reasons`) adds `domain_reasons` (JSONB, not null, default `{}`) to `governance_units` (`0208`'s table) and `governance_boundary` (`0200`'s table): the written reason for each wildcard or shared-host allowlist entry, keyed by the entry. A column on an existing table needs no grants. Every existing entry has no reason and keeps working ([reasons](POLICIES.md#allowed_domains)). Upgrade note: a held unit or boundary change that was waiting at upgrade and adds a wildcard or shared-host entry is refused when approved (`domain_reason_required`). Propose it again with a reason.
- `0447` (`0447_run_launch_governed`) adds the nullable `agent_runs.launch_governed` (`0001`'s table): whether a run's launch was governed, written by the launch and again by a queued run's start. NULL on every run created before it, which the owner checks read as a launch outside governance only for an operator-owned run or one with no unit. No grant changes.
- `0448` (`0448_assistant_token_kind`) admits `assistant` in `api_tokens.kind`'s CHECK (`0239`'s list) and lets an `assistant` token, like an `api` one, carry no CLI session (`api_tokens_cli_session_kind`); no row or grant changes.
- `0449` (`0449_egress_list_sources`) creates `egress_list_credentials`, `egress_list_sources` and `egress_list_bindings`: the list sources Wardyn fetches an allowlist or denylist from, the knob of each unit or of the boundary each one keeps, and the credential versions an Azure DevOps source reads with. It adds `list_stamps` (JSONB, not null, default `{}`) to `governance_units` and `governance_boundary`: the source and revision each bound knob holds. The migration grants `SELECT, INSERT, UPDATE, DELETE` on the three tables to every role that was granted `UPDATE` on `governance_units`, other than its owner; an app role outside those needs the same grant by hand on a split-role install, and until then the `/governance/list-sources` routes fail, `GET /governance` answers 500, the credential mask pass logs a warning each minute, and `wardyn_egress_list_sources_failing` is absent from `/metrics`. Erasure blanks a source's `created_by` and `updated_by` naming the person; a credential version's `created_by` stays. The task page is [operations/egress-list-sources.md](operations/egress-list-sources.md).
- `0450` (`0450_egress_list_source_writes`) adds `put` to the `op` CHECK of `governance_changes` (`0126`'s table), which no existing row can fail, and creates a trigger on `governance_units` and one on `governance_boundary` that refuses a write changing a knob an egress list source keeps (a `check_violation` named `egress_list_bound_knob`). The list's own commit passes. It catches a writer that does not know about list sources, such as a replica of an older release during a rolling upgrade or after a rollback. No table is new and no grant changes.
- `0451` (`0451_runner_labels`) creates `runner_labels`: each runner's labels by source, `runner_asserted` (proposed at registration) or `operator` (confirmed by a security operator). It grants `SELECT, INSERT, UPDATE, DELETE` on it to every role that holds `UPDATE` on `runners`, other than that table's owner. A downgrade stops reading it.
- `0452` (`0452_runner_drains`) creates `runner_drains`: one row for each registered runner an administrator drained (who, when and why). A drained runner takes no new sandbox; its running runs go on. The migration grants `SELECT, INSERT, DELETE` on it to every role granted `UPDATE` on `runners`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand; until then no run can be placed on a registered runner, the runner lists and a runner's detail answer 500, a lost run's revive answers 503, and a drain cannot be set. A downgrade stops reading the table.
- `0453` (`0453_drive_runner_places`) creates `drive_runner_places`: the organisation runner and runs namespace an administrator's pre-provisioned claim (`k8s_pvc_static`) is kept on, one row per drive, deleted with the drive (`user_drives`, `0054`'s table) and referencing `runners` (`0139`'s table) with no delete rule; alters no table; grants `SELECT, INSERT, DELETE` on it to every role that holds `UPDATE` on `runners`, other than its owner.
- `0454` (`0454_approval_policy_stamp`) adds `policy_generation`, `policy_digest` and `policy_mcp_server` to `approvals` (`0001`'s table): the policy a bound approval was raised under, which a decision is later checked against. Every existing row keeps generation 0, an empty digest and no server. It also creates the functions `approval_policy_exempt` and `approval_policy_current`; they run with the caller's own rights, so there is no grant to add.
- `0455` (`0455_approval_policy_fence`) adds the trigger `approvals_policy_fence` on `approvals` (`0001`'s table): approving or denying an approval raised under a policy no longer in force fails with SQLSTATE `WA001`, an older binary's decision included. This release's server closes the approval as `policy_changed` when it is the one deciding. The dedup index `approvals_pending_noncred_stamp_hash_uniq`, whose key adds the stamp, replaces `approvals_pending_noncred_hash_uniq`; the new index is built first, holding a lock on the table for its duration. Approvals pending at the upgrade carry no stamp, so none of them, a `credential_reauth`, `human_takeover` or `file_download` request apart, can be approved or denied afterwards: decide them before you upgrade. They still show as pending, with decisions off. This release's server closes one as `policy_changed` when an authorised person tries to decide it, or when a current proxy for the same run or MCP server, acting for the same subject, polls it, rejoins it or retries a credential for it and passes the policy check, and the agent asks again. Otherwise it may expire or be cancelled when the run ends; nothing sweeps at boot. An older binary's decision on one fails with `WA001` and closes nothing. No grant changes.
- `0456` (`0456_agent_runs_model`) adds `agent_runs.model` (`0001`'s table), text, not null, default `''`: the model a run picked from its model provider's list, written once at create. Every existing run gets `''`, which uses the harness's model as before. No row is rewritten and no grant changes.
- `0457` (`0457_agent_runs_usage`) adds nine columns to `agent_runs` (`0001`'s table): six nullable (`usage_cpu_seconds`, `usage_peak_memory_bytes`, `usage_source`, `usage_sampled_at`, `usage_counters` and `usage_observed_at`), `usage_final` and `usage_unobserved` as `NOT NULL DEFAULT false`, and `usage_overflow` as `NOT NULL DEFAULT 0`. It also adds the check `agent_runs_usage_check` (added `NOT VALID`, then validated), the table `run_usage_aggregates` (the fleet's cumulative run-usage histograms, at most 2 x 16 + 2 x 4 rows) and the partial index `agent_runs_usage_unobserved_idx`. Existing runs get NULLs, `false` and 0, and no row is rewritten. It grants `SELECT, INSERT, UPDATE` on `run_usage_aggregates` to every role that holds `UPDATE` on `agent_runs`, other than its owner, and nothing else. The index can be built `CONCURRENTLY` under that name before upgrading.
- `0458` (`0458_run_model_usage_url_template`) adds `run_model_usage.url_template` (not null, default empty): the path shape of a brokered model call whose answer no meter parser read, with every other segment `{id}` and no query. Rows from before stay empty. A new column on a table the app role already writes, so no grant changes.
- `0459` (`0459_run_output_offsets`) creates `run_output_captures` (each run's current capture generation) and adds nullable `capture_gen` and `start_off` to `run_output_chunks` and `capture_gen` and `total_bytes` to `run_outputs`, so a stream reader on any replica resumes at the same byte; rows an older release wrote stay NULL and serve no offsets. It creates `run_output_chunks_run_gen_idx`. It grants `SELECT, INSERT, UPDATE` on `run_output_captures` to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand.
- `0460` (`0460_run_inputs`) adds `agent_runs.input_count` and `agent_runs.inputs_staged_at` (`0001`'s table), both defaulted, so no existing run changes, and creates `run_inputs`. It grants that table to every role holding `UPDATE` on `agent_runs`, other than its owner.
- `0461` (`0461_agent_runs_trace_id`) adds `agent_runs.trace_id` (`0001`'s table), text, not null, default `''`: a traced run's trace id, minted once at create while `features.run_tracing` is on. Every existing run gets `''`, which is an untraced run. No row is rewritten and no grant changes.
- `0462` (`0462_agent_runs_token_recovery_seal`) adds `agent_runs.token_recovery_seal` (`0001`'s table), bytea, nullable: the run token recovery's last answer, sealed under a key only the asking proxy holds, so a proxy whose answer was lost can take the same token back. Every existing run gets `NULL`. No row is rewritten and no grant changes.
- `0463` (`0463_service_prewrapped_prefix`) adds `prewrapped_prefix` and `prewrapped_prefix_since` to `service_identities` (`0157`'s table), text, not null, default `''`, and nullable, and `registered_by` to `base_images` (`0031`'s table), text, not null, default `''`: the registry prefix a security admin gave a service identity for prewrapped images, and the service identity that registered an image. It also creates `service_image_check_work`, one row for each image check a service identity's registration started. No row is rewritten. The migration grants `SELECT, INSERT, UPDATE, DELETE` on the new table to every role granted `UPDATE` on `base_images`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants it by hand. A downgrade stops reading the columns and the table.
- `0464` (`0464_run_agent_config_status`) creates `run_agent_config_status`, one row per run that asked for agent config, deleted with the run; alters no table; grants `SELECT, INSERT, UPDATE, DELETE` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without the grant, every run that asks for agent config fails at dispatch: "the run's agent config request could not be stored".
- `0465` (`0465_audit_checkpoint_hybrid`) adds `alg_set` (text) and `signature_mldsa` (bytea) to `audit_checkpoints` (`0259`'s table), both nullable, with a CHECK that both are NULL or both are set (`ed25519+ml-dsa-87` and a 4627-byte signature). Every existing checkpoint gets both NULL. No row is rewritten, and the 64-byte `signature` CHECK, the append-only triggers and the table's grants are unchanged. It also creates `audit_signer_capabilities`, one row per server replica, and grants it `SELECT, INSERT, UPDATE, DELETE` to every role holding `EXECUTE` on `audit_append`, other than its owner, as `0259` grants `audit_checkpoints`. A downgrade stops reading the columns and the table. A replica of an earlier release stops signing at the first `checkpoint/3` row (`foreign_row`).
- `0466` (`0466_agent_runs_exit_code`) adds `agent_runs.exit_code` (`0001`'s table), integer, nullable: the agent's exit, written by the same statement that moves the run to its terminal state. Existing runs get NULL, and no row is rewritten.
- `0467` (`0467_run_recording_output`) adds `agent_runs.recording_output` (`0001`'s table), text, not null, default `''`, with a CHECK that it is `''` or `recording-only`: where a run's terminal output is kept, resolved once at dispatch. Every existing run reads `''`, which is stream. No grant changes.
- `0468` (`0468_run_outputs_fills_stdout`) adds `run_outputs.fills_stdout` (`0122`'s table), boolean, not null, default false: true on a recording row that filled a run's incomplete direct stdout, or replaced one that did. A complete stdout capture that lands later replaces only such a row. Every existing row reads false, and no row is rewritten. No grant changes.
- `0469` (`0469_shared_secret_valid_until`) adds the nullable `secrets.advisory_valid_until`, which the expiry sweep never reads; no grant changes. Task page: [operations/shared-secret-valid-until.md](operations/shared-secret-valid-until.md).
- `0470` (`0470_service_token_expiry_notice`) adds `api_tokens.expiry_warned_at` (`0045`'s table), nullable, and creates `service_token_notifications`, the sponsor notice outbox; grants `SELECT, INSERT, UPDATE, DELETE` on it to every role granted `UPDATE` on `api_tokens`, other than its owner. Without the grant, once a channel sets `service_token_expiring` the expiry sweep cannot queue the sponsor notice, so its transaction fails and no token is warned. No row is rewritten.
- `0600` (`0600_service_identity_controller`) adds `service_identities.controller`, not null and `false` for every existing row; it is set at create and never changes. A rollback to an older 0.11 binary needs `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true`, and every identity controller retired or suspended first. See [identity controllers](operations/api-tokens.md#identity-controllers).
- `0700` (`0700_run_pod_adoptions`) creates `run_pod_adoptions`: the terms of a run that adopts a pod Wardyn released, one row per such run, binding one pod; it grants `SELECT, INSERT, UPDATE, DELETE` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it a run that adopts a pod cannot be stored.
- `0701` (`0701_run_window_leases`) creates `run_window_leases`: the one open Mac or local window of a run under `WARDYN_HA`, its grant, surface, replica and lease expiry, deleted with its run; it grants `SELECT, INSERT, UPDATE, DELETE` to the roles that write `run_attach_leases`.
- `0702` (`0702_run_mcp_tool_digests`) creates `run_mcp_tool_digests`: the first descriptor digest a run's proxy saw for each tool of each of its MCP servers, with the tool's name kept only as its SHA-256, deleted with its run; it keeps at most 512 rows for each server of a run and 4096 for a run; it grants `SELECT, INSERT, UPDATE, DELETE` to every role granted `UPDATE` on `agent_runs`, other than that table's owner.
- `0703` (`0703_inbound_api_runs`) adds `inbound_trusts.scope` (`inbound` or `api_runs`) and `agent_runs.created_via_trust` (`0001`'s table), and lets `api_tokens` (`0045`'s table) hold `api_runs` tokens. It creates `inbound_exchange_replays` and grants it to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0704` (`0704_child_runs`) adds `agent_runs.parent_run_id`, `root_run_id` and `child_depth` (`0001`'s table), a run's place in a tree of child runs, with a check that all three are set together and that a tree is at most three runs deep below its first run. It creates `run_tree_model_tokens`: the model tokens every run of a tree has stored, kept on the tree's first run and deleted with it. It grants that table to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0705` (`0705_agent_runs_client_environment`) adds `agent_runs.client` and `agent_runs.environment` (`0001`'s table): the client and environment a run's launcher declared, empty on every existing row; no grant changes.
- `0706` (`0706_service_identity_sponsors`) creates `service_identity_sponsors`, the people who sponsor a service identity beside its sponsor, each kept only while the identity's sponsor is unchanged, and grants it to every role granted `UPDATE` on `service_identities`, other than its owner. It adds `service_identities.primary_since` (`0157`'s table), and `api_tokens.sponsor` and `sponsor_since` (`0045`'s table) with a check that the two are set together.
- `0707` (`0707_run_tree_root_max_tokens`) adds `run_tree_model_tokens.root_max_tokens` (`0704`'s table), nullable: the token budget of a tree's first run, kept when its first child run starts, so the tree's hold still knows it once that run has ended. It is null for every existing row.
- `0708` (`0708_governance_membership_change_id`) adds `governance_memberships.change_id` (`0207`'s table), nullable: the governance change that wrote an elevation, so its expiry event names that approval. It is null for every existing row.
- `0709` (`0709_endpoint_oidc_spent_states`) creates `endpoint_oidc_spent_states`: the hex SHA-256 of each model-provider endpoint sign-in state that a callback has used, with the time its attempt expires, so a state is used once on every replica and across restarts. A later callback deletes rows expired for an hour. It grants the table to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0710` (`0710_desktop_vm_resuming`) adds `desktop_vm_sign_ins.resuming_at` (`0230`'s table), nullable and null for every existing row: set before the guest is asked to continue a paused agent and cleared with the pause mark. A row that keeps it reports the pause as unconfirmed, and a pause stops the guest again before it answers paused. No privilege is granted: the app role already writes the table.
- `0711` (`0711_recording_erasure_pending`) creates `recording_erasure_pending`: a run whose recordings an erasure fenced but has not yet deleted, until the deletion succeeds; the retention sweep keeps that run's tombstone creator meanwhile. It adds a row for every existing fence on a run still kept, so an erasure finished before the upgrade keeps that tombstone's creator until the person's recordings are erased again. It grants `SELECT, INSERT, DELETE` on it to every role granted `UPDATE` on `agent_runs`, other than its owner.
- `0712` (`0712_agent_runs_teardown_owed`) adds `agent_runs.teardown_owed_at`, nullable: set just before a service identity's suspension, hand-over or retirement kills a run and cleared once that run's teardown is confirmed, so a repeated suspension or retirement finds a killed run whose teardown failed and finishes it before answering success. A repeated hand-over moves nothing and ends nothing, so after one reports runs not ended, suspend the identity. The migration also marks a service identity's killed run whose teardown an earlier release left unfinished: its sandbox not confirmed stopped, a revoke still owed, a proxy config left or a failed last `run.kill` row. A mark clears when that identity's runs are next ended (a suspension, retirement or hand-over ends them all; removing a sponsor ends only a run that sponsor started, once the sponsor is deactivated or their session was cut since the run began), and the run-history retention sweep keeps a marked run until then. To find them, run `SELECT created_by, id, state FROM agent_runs WHERE teardown_owed_at IS NOT NULL`. For a marked `KILLED` run, `POST /runs/{id}/kill` tears it down again without touching the identity's other runs, and answers `500` while a step still fails; it leaves the mark. A marked run that is still live gets its first kill from that call, and one that ended any other way refuses it with `409`. To clear the marks, suspend a suspended identity again, or `DELETE` a retired one again. Suspending an identity that is still active also ends all its live runs, so do that in a quiet window and resume it after. Until it clears, a mark keeps the run's row from retention, and the identity's next suspension, retirement or hand-over includes the run in its pass: it tears a `KILLED` run down again and clears the mark of one that ended on its own. A run on a revoked runner is sent no stop: Wardyn cannot reach a revoked runner, which contains its own sandboxes once it learns of the revocation. A run an older replica fails to tear down during the rollout is not marked. Stop it with `POST /runs/{id}/kill`. No privilege is granted: the app role already writes the table.
- `0713` (`0713_run_recording_seals`) creates `run_recording_seals`: the part a run's recorder marked as the last of its cast (null while the cast is open), and an epoch that every seal, and every opening of the cast, replaces. It adds `run_outputs.recording_seal`, nullable and null for every existing row: the epoch recording-derived output was read under. It grants `SELECT, INSERT, UPDATE, DELETE` on the new table to every role granted `UPDATE` on `agent_runs`, other than its owner. It was changed in place during 0.12.0 development: a development database whose `run_recording_seals` has `sealed_at` and no `epoch` applied the earlier form, unchecked at boot, and must be recreated.
- `0714` (`0714_secrets_pinned_version`) adds the nullable `secrets.pinned_version` and the `secrets_clear_stale_pin` trigger, which clears it when an older release rewrites the row; no grant changes.
- `0715` (`0715_run_tree_ledger_reconcile`) raises each `run_tree_model_tokens` row (`0704`'s table) to the tokens of every usage row its tree's runs keep, and sets `exhausted` when any of them is uncounted or partial. It never lowers a row and adds or removes none; it is re-runnable, and makes no grant changes.
- `0436` (`0436_user_type_incarnation`) adds `user_types.incarnation` (`0071`'s table), not null with a fresh `gen_random_uuid()` default, so every existing row gets its own value as the column is added: it marks one making of a type, which an edit never changes, so a token exchange can tell a type deleted and made again at the same id from the one it chose. No grant changes.
- `0441` (`0441_retired_governance_units`) creates `retired_governance_units` (`unit_id` primary key, `retired_at`): a unit delete records the id there in its own transaction, under the profile graph lock, and no unit is made at a recorded id again, so a run, a saved schedule's request or a pool use policy that still names a deleted unit is never governed by a new one. Ids of units deleted before it are still refused while something names them. Every role that was granted `DELETE` on the governance profiles table, other than its owner, gets `SELECT` and `INSERT` on the new table. Additive and idempotent.
- `0442` (`0442_run_pause_revoke`) creates `run_pause_revokes` (one row for each stopped pause of a run whose credentials were revoked: when the run token lineage was cut, how it was revoked, how many run-scoped approvals the pause ended), `run_pause_revoked_jtis` (each credential id the pause revoked, with its kind and target-side revoke state) and `run_pause_owed_events` (the `approval.expire` audit event owed for each approval the pause ended). No credential value is stored. Each is deleted with its run. It grants `SELECT, INSERT, UPDATE` on all three to every role granted `UPDATE` on `agent_runs`, other than that table's owner. A split-role install whose app role is not one of those, nor a member of one, nor covered by step 4's `ALTER DEFAULT PRIVILEGES`, grants the three tables by hand.
- `0443` (`0443_runner_session_holders`) creates `runner_session_holders`, the replica that holds each registered runner's session (deleted with the runner in `runners`, `0139`'s table), `runner_peer_replicas`, each server process's replica and internal address, and `run_output_repair_audits`, the audit events owed for complete output rows that replaced incomplete ones; alters no table; grants `SELECT, INSERT, UPDATE, DELETE` on all three to every role granted `UPDATE` on `runner_inventories`, other than its owner.
- `0085` is named for its `CREATE OR REPLACE FUNCTION push_content_paths_immutable()`,
  but it is not an instance of the hazard: it creates that function and the
  `push_content_paths` table in the same file, so the migrator owns both from the start.
- `0087` adds `agent_runs.preset` and `agent_runs.preset_version` beside its new
  `launch_presets` table.
- [`scripts/test-claims-match-code.sh`](../scripts/test-claims-match-code.sh) checks that list against the migration bodies, but only for an `ALTER TABLE` of a table created at or before `0049` and for any `CREATE OR REPLACE FUNCTION`. An `ALTER TABLE` of a table created later, as `0166` and `0169` do, is not checked there, so name it here when you add one.

> [!WARNING]
> The failure is loud and the boot is refused — but **it is not a rollback, and it does
> not leave the database where it found it.**

> [!WARNING]
> **Per-migration atomicity bounds ONE migration, not the sequence.**

- `applyMigration` wraps each file in its own transaction and records it in
  `schema_migrations` inside that same transaction, and `migrateOn` returns on the
  first error ([`internal/db/db.go`](../internal/db/db.go)).
- So a failure at migration *N* leaves `0…N-1`
  **committed and recorded** and only *N* rolled back.
- The database is
  **half-upgraded**, and wardynd's refusal to boot is a refusal to serve that
  state, not a repair of it.
- In the scenario above, `0050` and `0051` commit before
  `0052` fails on `api_tokens` and `schema_migrations` is left at `0051`; a failure
  at `0060` instead leaves `0050`–`0059` applied.
- Migrations are forward-only with
  no `down` path, so **restoring the pre-upgrade dump is the only supported recovery**.
- Putting the older binary back does not undo the migrations that
  already committed, and it does not boot over them.
- `migrateOn` lists the migrations
  `schema_migrations` records that the binary does not ship (`unknownAppliedMigrations`,
  [`internal/db/db.go`](../internal/db/db.go)) and refuses to boot, naming the newest one.
- With
  `WARDYN_ALLOW_UNKNOWN_MIGRATIONS` set it carries on over a schema whose one-way
  conversions it cannot read.
- Over a 0.8.6 schema it stops at the audit chain canary,
  whose direct insert the chain trigger refuses.
- And over an older one it fails at the
  first write the schema no longer supports (the first secret write, for the scenario
  above).
- The dump is the only way back.
- Take it before the upgrade, not after the
  refusal.
- The permission error itself has no way forward except giving the migrator
  ownership; do that on the restored database, not on the half-upgraded one.

Run this as the role you have today, the one in `WARDYN_PG_DSN`, with
`psql -v ON_ERROR_STOP=1` so the first failed statement stops the script rather
than leaving the later grants half-applied:

```sql
-- 1. The new LEAST-PRIVILEGE app role. Migrations create no roles by design
--    (0007_audit_least_privilege.sql: "deploy/infra territory").
CREATE ROLE wardyn_app LOGIN PASSWORD '…';
GRANT USAGE ON SCHEMA public TO wardyn_app;

-- 2. Full DML everywhere it needs it …
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO wardyn_app;

-- 3. … except audit_events, which is INSERT + SELECT and nothing else. This is
--    the point of the split: no UPDATE, no DELETE, no TRUNCATE — and no TRIGGER,
--    which would let the app role add its own BEFORE INSERT trigger that fires
--    after the shipped one (name order) and overwrite the hashes on the way in.
REVOKE UPDATE, DELETE, TRUNCATE, TRIGGER, REFERENCES ON audit_events FROM wardyn_app;

-- 3b. 0.8.6 and later: nothing writes audit_events directly. Every row goes in
--     through the SECURITY DEFINER function audit_append, so the app role gets
--     EXECUTE on it and loses INSERT. The migration that converts the table
--     (0111) does this once for every role that held INSERT at the upgrade;
--     run it yourself for a role you create after that. The same GRANT ALL
--     TABLES in step 2 also reached the table's partitions and its bookkeeping
--     tables, so take their write privileges back too. The loop below reaches
--     every partition, audit_events_legacy included while it exists.
REVOKE INSERT ON audit_events FROM wardyn_app;
REVOKE INSERT, UPDATE, DELETE, TRUNCATE, TRIGGER, REFERENCES
  ON audit_partition_meta, audit_chain_anchors FROM wardyn_app;
DO $$
DECLARE p regclass;
BEGIN
  FOR p IN SELECT inhrelid::regclass FROM pg_inherits WHERE inhparent = 'audit_events'::regclass LOOP
    EXECUTE format('REVOKE INSERT, UPDATE, DELETE, TRUNCATE, TRIGGER, REFERENCES ON %s FROM wardyn_app', p);
  END LOOP;
END $$;
GRANT EXECUTE ON FUNCTION
  audit_append(uuid, timestamptz, uuid, text, text, text, text, text, text, jsonb),
  audit_ensure_partitions(integer),
  audit_partition_digest(text),
  audit_retention_drop(text, text, text, text),
  audit_retention_set_policy(integer),
  audit_retention_partitions(text, boolean),
  audit_retention_window() TO wardyn_app;

-- 3c. The blanket GRANT in step 2 also reached tables whose migration took the app role's
--     writes away on purpose: 0427 left it SELECT only on windows_licence_leases (a trigger
--     the migrator owns takes and frees the seat), and 0433 left it SELECT only on
--     drive_reclaim_unknown_holders (a row it could delete would let a drive reclaim pass).
--     Take them back again, but only on a database that has applied the migration, since
--     the table does not exist before it. Run it after step 2 on a database already past them.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM schema_migrations WHERE filename = '0427_windows_licences.sql') THEN
    REVOKE ALL ON windows_licence_leases FROM wardyn_app;
    GRANT SELECT ON windows_licence_leases TO wardyn_app;
  END IF;
  IF EXISTS (SELECT 1 FROM schema_migrations WHERE filename = '0433_drive_reclaim_unknown_holders.sql') THEN
    REVOKE ALL ON drive_reclaim_unknown_holders FROM wardyn_app;
    GRANT SELECT ON drive_reclaim_unknown_holders TO wardyn_app;
  END IF;
END $$;

-- 4. Every FUTURE migration creates its tables as the MIGRATOR, and a new table
--    grants the app role nothing. Without this line the next upgrade boots an
--    app role that cannot read its own new tables. The second line does the same
--    for the functions a later release adds. A migration can still take some
--    of this back on purpose: a new audit partition keeps only SELECT
--    (audit_ensure_partitions takes the rest back as it creates each month),
--    and step 3c lists the tables a migration left with fewer verbs.
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO wardyn_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT EXECUTE ON FUNCTIONS TO wardyn_app;
```

- Then set **`WARDYN_PG_MIGRATE_DSN` to the DSN you were already using** and point
  `WARDYN_PG_DSN` at `wardyn_app`, and restart.

> [!WARNING]
> Do **not** grant `wardyn_app`
> membership in the owner role and do not make it a superuser.
> Either one hands
> back every privilege the split just removed, and the boot check below is written
> to catch exactly that.

- **wardynd verifies the claim rather than asserting it.**
- On the next boot it queries whether the app role can reach past the guard by any
  of SEVEN routes, each held directly or through a role it can `SET ROLE` into
  (`db.AuditDDLBypassRoutes`):
  - membership in a superuser role or one that can gain its access, membership in
    the owner role of `audit_events`, one of its partitions or its bookkeeping
    tables, the `TRIGGER` privilege on any of those,
  - ownership of a function in the table's schema or run by its triggers, the
    `CREATE` privilege on that schema, a `SECURITY DEFINER` function there without
    a `search_path` that ends in `pg_temp`,
  - or (PostgreSQL 15+) the `SET` privilege on the
    `session_replication_role` parameter.
- And it logs one of two lines:
  - `migrations applied via WARDYN_PG_MIGRATE_DSN … app role is a verified
    non-owner of audit_events — the append-only guard is DDL-protected`
  - `WARDYN_PG_MIGRATE_DSN is set but the app role (WARDYN_PG_DSN) can still reach past
    audit_events' append-only guard by the route(s) named here — DDL protection is NOT in effect`
- The second line now carries a `bypass_routes` field naming the route(s) that
  fired, because the remedy differs per route.
- The first two are closed by connecting as a different role, and the others by:
  - a `REVOKE TRIGGER` on the table, its partitions and its bookkeeping tables,
  - `ALTER FUNCTION … OWNER TO` the migrator,
  - `REVOKE CREATE ON SCHEMA` from the app role and from `PUBLIC`, once the migrator
    holds its own `CREATE` there (it creates every new table there),
  - `ALTER FUNCTION … SET search_path = pg_catalog, pg_temp` once its body
    qualifies every name,
  - and `REVOKE SET ON PARAMETER session_replication_role`, which no amount of
    role-swapping reaches.

The second line means the split did not take; the deployment is no worse off than
single-DSN mode, and no better.

- **With the split, every start also compares the migrations the two DSNs record.**
- wardynd refuses to start when `schema_migrations` read through `WARDYN_PG_DSN` differs
  from the one `WARDYN_PG_MIGRATE_DSN` just migrated, and the refusal names `WARDYN_PG_DSN`;
  point both DSNs at the same database and `search_path`.
- The app role needs `SELECT` on `schema_migrations` for this check, which the script above
  grants; a start that cannot read it is refused, so grant the app role `SELECT` on
  `schema_migrations`.

> [!NOTE]
> **Why a role with SELECT and EXECUTE can write to a hash-chained table at all.**

- Since
  0.8.6 no role inserts into `audit_events`.
- Every row goes in through `audit_append`, a
  `SECURITY DEFINER` function that runs as its owner — the migrator, which also owns the
  table.
- So allocating `seq` and `recorded_at`, reading the chain head and advancing the
  high-water mark are the owner's acts, not the caller's.
- Before `0057` a split deployment
  hit `permission denied for sequence audit_events_seq_seq` on **every** audit insert,
  which pushed every write to the spool and refused every credential mint.
- Keep the
  migrator as the owner of the table, the sequence and the functions; that pairing is what
  makes the posture work.
- wardynd checks it at boot: a serving role that cannot `EXECUTE`
  `audit_append` refuses to start and names the `GRANT`, and a function any role may execute
  is reported on a `WARN` line with the `REVOKE`.

> [!NOTE]
> **Single-DSN installs keep one gap.**

- The one role owns the table, so the INSERT privilege
  cannot be taken from it.
- The chain trigger refuses any row `audit_append`
  did not allocate, which stops a mistaken or out-of-tree writer, not an owner who edits the
  trigger.
- The boot log says so on a `NOTICE` line ("app role can INSERT directly").

## Kubernetes: day-2

- The four sections above — backup, restore, the age key, upgrades — are written
  against compose and none transfers verbatim to the chart; this section is the k8s
  form of the same four questions.
- Every command below was run once against the
  throwaway cluster [`deploy/kind/quickstart.sh`](../deploy/kind/quickstart.sh)
  builds (`make kind-quickstart`), and the outputs shown are that run's; substitute
  your own release, namespace and Postgres.
- That cluster is demo-grade (a single
  Postgres pod with no PVC) — a place to rehearse, not a template.

### `helm upgrade`, and why `--wait` is not optional

- Migrations are forward-only, applied on boot, no `down` path.

wardynd on k8s runs
the identical `internal/db` code, so **take the dump before the upgrade**, through
the Postgres you run or through `kubectl exec` if it lives in the cluster:

```sh
kubectl -n wardyn exec deploy/postgres -- \
  pg_dump -U wardyn wardyn > wardyn-$(date +%F).sql
```

Then upgrade — passing the install's values, from the file you keep them in:

```sh
helm -n wardyn upgrade wardyn ./deploy/helm/wardyn \
  -f your-values.yaml --set image.tag=<new-tag> --wait --timeout 5m
```

If your values pin `image.digest`, change the digest in the same upgrade. The chart pulls the digest
(`repo:tag@digest`), so a new tag beside the old digest runs the old image, which may then refuse the database the
new release migrated. Read the new digest from the registry, verify that digest, upgrade with it, and check what
runs:

```sh
docker buildx imagetools inspect ghcr.io/cjohnstoniv/wardynd:<new-tag>     # the "Digest:" line is <new-digest>
cosign verify \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v<new-tag>" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/cjohnstoniv/wardynd@<new-digest>"
helm -n wardyn upgrade wardyn ./deploy/helm/wardyn \
  -f your-values.yaml --set image.tag=<new-tag> --set image.digest=<new-digest> --wait --timeout 5m
kubectl -n wardyn get deploy/wardyn \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="wardynd")].image}'   # ends in @<new-digest>
```

`/healthz`'s `version` field then names the new release. A mirror works the same way with its own repository in
place of `ghcr.io/cjohnstoniv/wardynd`; verify the digest, which a mirror keeps.

Keeping the values in a version-controlled file makes what is deployed reviewable,
and it steps around two Helm sharp edges.

> [!WARNING]
> **The first: `helm upgrade` reuses the previous release's values *only while you
> pass no `--set`/`-f` at all*.**

- Add a single `--set` and Helm resets everything
  else to chart defaults — dropping exactly the values a Wardyn install cannot run
  without (`auth.adminToken.*`, `k8s.proxyImage`, `serviceAccount.automount`,
  `secrets.ageKeyFromSecret`).
- The chart catches that rather than render a crippled
  install, so such an upgrade fails at render time naming the missing one:

```console
$ helm -n wardyn upgrade wardyn ./deploy/helm/wardyn --set image.tag=<new-tag> --dry-run
Error: UPGRADE FAILED: execution error at (wardyn/templates/secret.yaml):
wardyn: the public API would 401 every request. Set auth.adminToken.secretRef.name
(external Secret), auth.adminToken.value (inline demo), env.WARDYN_ADMIN_TOKEN, or
env.WARDYN_OIDC_ISSUER for SSO — [...]
```

- (Helm prints a `templates/secret.yaml:<line>:<col>` location alongside that
  message; the line moves whenever the template does, so match on the message.)
- A
  refusal is the good case, and dropping `secrets.ageKeyFromSecret` earns one too.
- On an external-DSN install the chart refuses any render with no age identity
  wired, rather than letting the reset render cleanly and take the pod down at boot
  (see [the age key](#the-age-key-is-a-secret-and-the-default-loses-your-secrets-on-boot-2)
  below).

> [!WARNING]
> **The second, and why `--reuse-values` is not the fix for the first: it makes
> the PREVIOUS release's values win over the new chart's.**
> **So a default the new
> version CHANGED silently keeps its old value.**

- `--reuse-values` hands the templates the PREVIOUS release's coalesced values
  in place of the new chart's `values.yaml`, then layers your `-f`/`--set` over
  them.
- So a block the new version merely ADDED is **absent, not defaulted**.
  - The old release never carried the key, so the template reads `nil`, and
    what keeps that render alive is the `| default dict` guard.
  - Measured on `0.8.6`: an install upgraded with `--reuse-values` and no
    `runner.sandbox` of its own renders no `WARDYN_SANDBOX_DEFAULT_*` env.
  - wardynd then keeps its compiled-in `2000m`/`4096Mi` — the size the chart
    installs before `0.8.6`, arriving under a new version's name.
  - Carry the block in `your-values.yaml`, or take `--reset-then-reuse-values`
    below, and check the sandbox sizes after any `--reuse-values` upgrade that
    crossed a release which added one.
- The other direction costs too: every key the previous map *does* carry wins,
  including keys it carried only because they were that chart's defaults, never
  because you chose them.
  - So the day a release CHANGES a default rather than adding one, a
    `--reuse-values` upgrade keeps the old value, with nothing at render time
    to say so.
  - A hardened NetworkPolicy port list, a probe path, a security context.
- Use
  `--reset-then-reuse-values` instead (Helm ≥ 3.14: starts from the NEW chart's
  defaults and layers only your explicit overrides on top), or better, pass `-f
  your-values.yaml` as above and keep that file the source of truth.

> [!NOTE]
> (The `| default dict` guards in `templates/networkpolicy.yaml` and
> `templates/rbac.yaml` are **null**-robustness, not `--reuse-values`
> robustness: they cover a key that is PRESENT and explicitly `null`, which is
> what `--set uiSandbox=null` or an operator clearing a block by hand produces.
> That is the case the chart's own render checks exercise.)

- The new pod applies only the migration files `schema_migrations` does not already
  record; re-running the same version applies nothing and the count is `0`:

```console
$ kubectl -n wardyn get pods -l app.kubernetes.io/name=wardyn
NAME                      READY   STATUS    RESTARTS   AGE
wardyn-66c8f746c4-2b5mq   1/1     Running   0          25s

$ kubectl -n wardyn logs deploy/wardyn | grep -c "applied migration"
<n>
```

- A non-zero count is the expected shape of a version bump, not a warning.
- It is
  `0` only when the schema was already current.

> [!IMPORTANT]
> **`--wait` (or `--atomic`) is required.**

- Without it
  `helm upgrade` reports on the API objects it wrote, not on whether anything came
  up.
- A deliberately broken upgrade on this cluster printed `STATUS: deployed` and
  exited `0` while its only pod sat in `CrashLoopBackOff`, and `helm history` later
  recorded that same revision as a clean `Upgrade complete`.
- Helm's release status
  is not a health signal.
- Re-check `/healthz` after every upgrade — the
  quickstart's own probe asserts `.runner == "k8s"` rather than accepting any
  `200`, for the same reason.
- There is still no rollback.
- `helm rollback` restores the previous *manifest*,
  which is the wrong half: the schema stays migrated, and the older wardynd it
  reinstates is the unsupported combination named above.
- Use it for a bad *config*
  change (a wrong env var, a wrong image tag within one schema generation).
- For a
  bad *release*, the dump is the rollback.

### Stopped-writer upgrade

- Some migrations convert existing rows and must not run beside a writer; 0.8.6's audit conversion is the first.

> [!WARNING]
> **Take a dump first; the audit conversion is one-way.**

- Upgrading needs Postgres 13 or newer:
  `0107_pg13_floor` refuses an older server by name. Migrations commit one file at a time, so on an upgrade that
  skips releases the files numbered before it commit first, and the previous release then will not start against
  them. Check the server (`SELECT version();`) and take a dump before you upgrade.
- The default path is already a stopped-writer path.
- The chart's `Recreate` strategy tears the old pod down, which
  releases its single-instance lock, before the new pod starts and migrates; compose does the same with
  `docker compose down` first.
- If you want the migration to finish before any new wardynd serves, run it alone with
  `wardynd -migrate-only`.
- It takes the single-instance lock on one connection, runs the same migration on that
  connection, and exits without serving.

```sh
# 1. Stop every writer. Under the chart, this is the step that matters:
kubectl -n wardyn scale deploy/wardyn --replicas=0
# 2. Run the migration once, from the NEW image, with the DSN the Deployment uses
#    (WARDYN_PG_MIGRATE_DSN when you split roles). Any Job that runs
#    `wardynd -migrate-only` in the new image works; wait for it to complete.
#    Values that pin image.digest: run it from ghcr.io/cjohnstoniv/wardynd@<new-digest>,
#    the digest verified as above.
# 3. Upgrade the release; the new pod finds nothing left to migrate. Values that
#    pin image.digest must pass the digest step 2 ran, or the old digest still wins:
helm -n wardyn upgrade wardyn ./deploy/helm/wardyn -f your-values.yaml --set image.tag=<new-tag> --set image.digest=<new-digest> --wait --timeout 5m
#    Values that pin no digest drop --set image.digest.
```

- `-migrate-only` exits `0` after migrating, `1` when the migration fails (or no database is configured), and `3`
  when it refused to start.
- It refuses, naming the reason, in two cases:
  - another session holds the single-instance lock: a serving wardynd, or another `-migrate-only`; and
  - any other client is connected to the database, whether or not a lock is held. The lock is not enough on its
    own, because a replica started with `WARDYN_HA` never takes it. A migrator role sees other
    roles' sessions by user and application name, so the check holds under a split `WARDYN_PG_MIGRATE_DSN`.
- A wardynd that boots while `-migrate-only` runs does not run a second migration beside it. One that connects
  before the job has checked for other clients makes the job refuse. One that finds the migration lock held waits
  for it, then, unless started with `WARDYN_HA`, claims the single-instance lock: it serves if the job has released
  that lock by then, and exits if not. A pod that must not serve yet has to stay scaled to zero.
- The migration's time bound is `WARDYN_MIGRATE_TIMEOUT` (default 5 minutes),
  and the chart's startup probe window follows it: 90 seconds to connect, the timeout, and 120 seconds of slack.
- Raise it in `env` or `extraEnv` as `h`, `m` and `s` units only.

> [!IMPORTANT]
> **Under `ha.enabled`, no replica holds the lock**, so nothing the lock does stops writers there:
> `kubectl scale --replicas=0` is the only pre-step that does.
> `-migrate-only` will still refuse while any replica
> is connected, but it is the scale-down that makes the run possible.

#### What the audit conversion does (`0111_audit_partitioned`, `0112_audit_chain_partitioned`)

- `audit_events` becomes a table range-partitioned by month on a new, server-assigned `recorded_at`.
- Every
  existing row keeps its place in the chain, its hash and its `seq`, and lands in one partition,
  `audit_events_legacy`, whose upper bound is the moment of the conversion.
- The conversion is one transaction and
  it commits with the append-only, chain and TRUNCATE guards already armed, so a crash at any point leaves the
  table guarded.
- `audit_ensure_partitions(12)` then creates the current month and twelve more, at every boot, before
  the listener; an insert into a month that does not exist fails and waits in the audit spool until it does.

- **0.8.5 writers are refused.** A 0.8.5 binary inserts directly with no `seq` or `recorded_at`; the chain trigger
  refuses that row, and the converted schema is one a 0.8.5 binary will not start against (it does not ship
  `0111` or `0112`). The chart's `Recreate` strategy is what keeps one from writing during the upgrade.
- **The history stays together.** Every row from before the conversion is in `audit_events_legacy`, one
  partition that ends at the moment of the conversion.
- **An index you built out of band** on `audit_events` (beyond the ones Wardyn ships) stays on
  `audit_events_legacy`; the partitioned table starts with Wardyn's own set. Re-create yours on the parent if you
  need it on the months to come.
- **Grants.**
  - Every role that could `INSERT` into `audit_events` before the upgrade is granted `EXECUTE` on
    `audit_append` and `audit_ensure_partitions` in the same transaction, found from the table's ACL rather than by
    name, and only then loses `INSERT`.
  - The later migrations of this release (`0119`, `0123`) grant their functions
    to the roles that hold `EXECUTE` on `audit_append`.
  - Roles that could `SELECT` keep it.
  - A role you add later needs the
    `GRANT EXECUTE` line in the recipe above.
- **Time.**
  - The cost is one scan of the existing rows to prove the legacy bound, one index build on them, and
    the lock waits.
  - Measured on Postgres 13 and 17 in a container on a shared development machine, over rows
    with the audit log's columns, bulk-loaded without chain hashes.
  - (The scan and the index build do not read them.)
  - A `psql` timing of the `0111` transaction, with the twelve months of partitions inside it, and `0112` adding
    under 10 ms:

    | Rows before the conversion | Postgres 13 | Postgres 17 |
    |---:|---:|---:|
    | 100 000 | 0.3 s | 0.1 s |
    | 1 000 000 | 0.7 s | 0.4 s |
    | 3 000 000 | 1.8 s | 1.0 s |
    | 12 000 000 | 6.2 s | not measured |

  - Scale the figures to your own row count; they are an order of magnitude, not a promise.
  - The chart's startup
    probe window is derived from `WARDYN_MIGRATE_TIMEOUT` (above): if your table is larger than the figures cover,
    raise the timeout rather than letting the probe kill a migration that is making progress.

- **Switching on 0.10.2's issuer portals and service grants.** Both stay off until an admin calls `POST /api/v1/admin/portal-issuers/activate`, once, after every older wardynd is stopped. The steps and what the call checks are under [issuer portals](operations/api-tokens.md#switch-issuer-portals-on). Until then a write that adds a service grant to a model provider answers 409 `service_grants_not_activated`.

### Backup: what `pg_dump` carries here, and what it does not

- The chart renders no database.
- `postgres.dsn` points at a Postgres you operate,
  so the backup is your Postgres's own backup story — Wardyn adds no mechanism.
- The differences from the Compose recipe are:
  - **Recordings are NOT in the dump on a stock chart install.**
    - The chart pins
      the recording store itself ([`deploy/helm/wardyn/values.yaml`](../deploy/helm/wardyn/values.yaml), the
      `persistence` block) — `fs` on the PVC, or `off` — the *opposite* of wardynd's
      own `pg` default the compose recipe relies on to sweep asciicasts up with the
      database.
    - With `persistence.enabled=false` (the shipped default) the store is
      `off` and replay is off, so there is nothing to lose.
    - Turn
      `persistence` on and every asciicast lives on that PVC alone: `pg_dump` will
      not carry them, and the PVC needs its own snapshot.
    - Setting
      `env.WARDYN_RECORDING_STORE=pg` instead puts them back in the dump.
  - **The age key is a Secret, not a `.env` line.** See below; still the item that
    makes the difference between a restorable dump and a file of undecryptable
    ciphertext.
  - **Pending audit fallback is a backup target.**
    - `WARDYN_AUDIT_SPOOL` renders to
      `/tmp/audit-spool.jsonl` on a stock install and onto the PVC beside the
      recordings once `persistence` is on (`templates/deployment.yaml`), so turning
      persistence on includes the spool and its sidecars in that volume's snapshot.
    - Undrained events and quarantined lines can be absent from `pg_dump`; preserve
      them with the matching database backup and restore them before startup.
    - Follow
      [Audit fallback recovery](#audit-fallback-recovery), including its cursor and
      snapshot-consistency limits.
    - On the default `emptyDir`, scaling to zero or
      replacing the pod loses these files: drain or preserve them first.

### Restore: rehearse into a scratch database first

`wardynd -recovery-rehearse` proves a whole recovery set on a scratch database: [Recovery set and restore rehearsal](operations/recovery-rehearsal.md#kubernetes-the-rehearsal-pod). The manual check below is the fallback for a plain dump.

Two steps are Wardyn's, and both are cheap:

**1. Preserve any current fallback state, then stop the control plane.**

- On the
  default ephemeral spool, copy any pending spool/sidecars and quarantine before
  scaling to zero; deleting the pod discards them.
- Nothing may run against the
  database mid-restore.
- The compose recipe's
  "start Postgres alone" becomes a scale-to-zero, which on a chart install is the
  whole control plane:

```console
$ kubectl -n wardyn scale deployment/wardyn --replicas=0
deployment.apps/wardyn scaled
$ kubectl -n wardyn rollout status deployment/wardyn --timeout=60s
deployment "wardyn" successfully rolled out
```

**2. The age key must already be in place** — the same "age key FIRST" ordering as
compose (next section for what happens when it is not).

- Then restore the way your Postgres restores, keeping `-v ON_ERROR_STOP=1` —
  without it `psql` walks past a failed statement and still exits `0`, leaving a
  half-loaded database that looks clean.
- Before doing that to real data, rehearse
  the dump into a scratch database. It proves the file loads, costs nothing, and
  touches no live row:

```console
$ kubectl -n wardyn exec deploy/postgres -- createdb -U wardyn wardyn_restorecheck
$ kubectl -n wardyn exec -i deploy/postgres -- \
    psql -U wardyn -v ON_ERROR_STOP=1 -q wardyn_restorecheck < wardyn-2026-08-20.sql
$ echo $?
0
$ kubectl -n wardyn exec deploy/postgres -- psql -U wardyn -d wardyn_restorecheck \
    -c "SELECT count(*) AS audit_events FROM audit_events;" \
    -c "SELECT count(*) AS migrations FROM schema_migrations;" \
    -c "SELECT name FROM secrets ORDER BY name;"
 audit_events
--------------
          <n>
(1 row)

 migrations
------------
          <n>
(1 row)

        name
---------------------
 wardyn-signing-key
 wardyn-ssh-host-key
(2 rows)

$ kubectl -n wardyn exec deploy/postgres -- dropdb -U wardyn wardyn_restorecheck
```

- Read that last query closely.
- `secrets` is where the control plane's own keys live
  — the signing key and, with `ssh.enabled`, the gateway host key.
- So those two
  rows returning is the difference between a restored database and a restored
  *install*.
- Present is not decryptable, though, and no `SELECT` tells you which you
  have.
- On k8s the control plane answers that the moment you scale back to one,
  because it reads its own signing key out of that table before it serves anything.
- A
  key that does not match the restored ciphertext is a failed rollout, not a
  surprise at first use — the next section.
- With signing on (the default) `secrets` also holds `wardyn-audit-receipt-key`. A restore that lacks it mints a new key, and the signer then stops with `foreign_row`, because the newest stored checkpoint is signed by a key it does not hold. Restore the row from the backup ([Signed checkpoints and receipts](#signed-checkpoints-and-receipts)). `wardyn-audit-receipt-hybrid-key` needs the same care, but the outcome depends on the head. A restore that lacks it mints a new pair for the same Ed25519 key under a new key id. A signer reads only the newest stored checkpoint, and a `/2` may follow a `/3`. If that newest one is a `/3` signed under the lost key id, the signer stops with `foreign_row`, and it stays stopped until it restarts. A pin that holds the lost pair refuses a file with the new pair ("pinned key ... is missing"); an Ed25519-only pin may accept a new pair the old key endorsed. Restore both original rows before any signer starts, where you can. A signer already stopped on the unchanged head needs the row restored and a restart. Once a replacement pair has written a `/3` head, check the head and your pins before you restart anything.

### The age key is a Secret, and the default loses your secrets on boot 2

- Three ways to wire the key, and the chart refuses both ways of getting it wrong
  ([`deploy/helm/wardyn/templates/secret.yaml`](../deploy/helm/wardyn/templates/secret.yaml)):

| `postgres.dsn` mode | age key value | What injects `WARDYN_AGE_KEY` |
|---|---|---|
| inline (`dsn.value`) | `secrets.ageKey` | 🟢 the Secret the chart creates |
| external (`dsn.secretRef.name`) | an `age-key` entry in **that** Secret | 🟢 `secrets.ageKeyFromSecret=true` |
| external | a Secret you manage, named by `secrets.ageKeySecretRef` (key `age-key` by default) | 🟢 that Secret |
| external | `secrets.ageKey` | ⛔ **render fails** — it would be silently dropped |
| external | none wired at all | ⛔ **render fails** — unless `secrets.allowEphemeralAgeKey=true` |

- `secrets.ageKey` defaults to empty and `ageKeyFromSecret` to `false`, so an
  external-DSN install wiring neither would get **no** stable identity: wardynd
  mints an ephemeral one per boot.
- That install works perfectly once.
- Its second
  boot cannot decrypt what its first wrote.
- Because the control plane readies
  its stored secrets during startup, before it loads its own keys
  (`convertSecretStore`, [`cmd/wardynd/secret_store.go`](../cmd/wardynd/secret_store.go), then `loadOrCreateSecret`,
  [`cmd/wardynd/boot_keys.go`](../cmd/wardynd/boot_keys.go)), it fails closed there, before serving.
- That is a
  `CrashLoopBackOff`, not a degraded pod.
- Hence the
  last row: the chart stops the install at render.

```console
$ helm template wardyn ./deploy/helm/wardyn \
    --set postgres.dsn.secretRef.name=wardyn-db --set auth.adminToken.value=t
Error: execution error at (wardyn/templates/secret.yaml): wardyn:
postgres.dsn.secretRef.name="wardyn-db" is a PERSISTENT Postgres, but no age
identity is wired, so wardynd generates an ephemeral one at every boot. [...]
Throwaway install where losing every stored secret on restart is fine:
secrets.allowEphemeralAgeKey=true renders anyway.
```

- Taking that escape hatch — `--set secrets.allowEphemeralAgeKey=true` — renders the
  broken install, which then `CrashLoopBackOff`s on boot 2 with:

```console
$ kubectl -n wardyn logs -l app.kubernetes.io/name=wardyn --tail=2
WARN wardynd: generated ephemeral age identity; secrets are LOST on restart. Persist one with `wardynd -gen-age-key` + set WARDYN_AGE_KEY public_recipient=age1qgu93czj2ksk2g3j4x3rq52kyaw5xkjetd7g38cn63gdl2az4eqsyztpgs
ERROR wardynd: fatal err="refusing to start: WARDYN_AGE_KEY is unset, but […] stored secrets are sealed under an age key — an ephemeral key would make every one unreadable; […] delete them (BEGIN; DELETE FROM secrets WHERE enc_version=3 AND (owned_by, kek_id) IN (SELECT owner, 'pk:v' || version FROM principal_keys WHERE purpose='cred' AND destroyed_at IS NULL AND (kek_id LIKE 'local:%' OR kek_id LIKE 'local/%')); UPDATE principal_keys SET destroyed_at='epoch', wrapped_key=NULL, handle=NULL WHERE destroyed_at IS NULL AND (kek_id LIKE 'local:%' OR kek_id LIKE 'local/%'); DELETE FROM secrets WHERE enc_version=0 OR kek_id LIKE 'local:%' OR kek_id LIKE 'local/%'; COMMIT;) and boot with a persistent key from `wardynd -gen-age-key`"
```

- That is the correct behaviour — the boot refuses rather than mint a fresh key
  over rows no key it holds can open, which would strand them permanently instead
  of loudly.
- But it is unrecoverable from inside the cluster:
  [Rotating the age key](operations/secrets-and-keys.md#rotating-the-age-key) re-encrypts a store you can still
  *read*, and the key that reads this one is exactly what is missing.
- When that key
  was a Secret you deleted, the fix is "put the original Secret back", never
  "generate a new one".
- Back the Secret up off-cluster, wherever the DSN Secret is
  backed up, and treat deleting it as equivalent to deleting the database.
- When the key was ephemeral there is no original to put back: it lived only in
  the first pod's memory, so every row it sealed is lost, and so is every per-person
  key it wrapped.
- Remove them, wire a
  persistent key (`wardynd -gen-age-key`), and start again; Wardyn's own boot keys
  are among the rows and are minted afresh, and every stored secret has to be set
  again:

```sh
psql "$WARDYN_PG_DSN" -c "BEGIN; DELETE FROM secrets WHERE enc_version=3 AND (owned_by, kek_id) IN (SELECT owner, 'pk:v' || version FROM principal_keys WHERE purpose='cred' AND destroyed_at IS NULL AND (kek_id LIKE 'local:%' OR kek_id LIKE 'local/%')); UPDATE principal_keys SET destroyed_at='epoch', wrapped_key=NULL, handle=NULL WHERE destroyed_at IS NULL AND (kek_id LIKE 'local:%' OR kek_id LIKE 'local/%'); DELETE FROM secrets WHERE enc_version=0 OR kek_id LIKE 'local:%' OR kek_id LIKE 'local/%'; COMMIT;"
```

- In one transaction it deletes the credentials sealed under per-person keys the
  lost key wrapped, marks those keys destroyed as an erasure does, and deletes the
  rows sealed under the lost key; keys and rows under a key service or a declared
  key domain stay.
- Sealed audit fields under those keys then read `[erased]`, but audit rows still
  show the people they name: the keys are marked destroyed as of 1970, so the
  reset's time is not recorded on the key rows. The statement writes no audit row.
- If `WARDYN_PLATFORM_KEY_FILE` was set, keep that file: the boot-key rows under it
  are not lost — change every `kek_id LIKE 'local/%'` to `kek_id LIKE 'local/cred:%'`
  in the statement, so it keeps the `local/platform:` rows.
- **Rotating it on k8s** uses the same runbook
  ([Rotating the age key](operations/secrets-and-keys.md#rotating-the-age-key)), with two differences.
- First, "stop the daemon" is a scale-to-zero — the Deployment *is* the daemon:

```sh
kubectl -n wardyn scale deploy/wardyn --replicas=0
kubectl -n wardyn wait --for=delete pod -l app.kubernetes.io/name=wardyn --timeout=2m
```

- Second, **run the rotation from outside the cluster, not in a Pod.**
- `-rotate-age-key` needs only `WARDYN_PG_DSN`, `WARDYN_AGE_KEY` and a writable
  path for the key file — port-forward Postgres and run the same `wardynd` binary
  on your workstation, exactly as the compose runbook does.
- A one-shot Pod is the awkward path.
- The wardynd image is distroless with no shell
  ([`deploy/compose/Dockerfile.wardynd`](../deploy/compose/Dockerfile.wardynd)).
- So there is nothing in it to seed the key
  file with or copy the result back out, and the `.bak` would die with the Pod.

```sh
kubectl -n wardyn port-forward svc/<your-postgres> 15432:5432 &
WARDYN_PG_DSN='postgres://…@127.0.0.1:15432/wardyn?sslmode=disable' \
  WARDYN_AGE_KEY="$(kubectl -n wardyn get secret <name> -o jsonpath='{.data.age-key}' | base64 -d)" \
  ./bin/wardynd -rotate-age-key ~/.wardyn/age.key
```

- Then write the new value into the Secret the Deployment reads
  (`secrets.ageKey`, the `age-key` entry of the external-DSN Secret or the Secret
  `secrets.ageKeySecretRef` names — see the table above) and scale back up.
- Keep the old Secret value **and** the Postgres
  backup until the rotated deployment is confirmed working; on k8s those are the
  rollback, since the Secret, not `<key-file>.bak`, is what the chart reads.

### The SSH host key survives restarts — because the age key does

- The SSH gateway (`ssh.enabled`) carries no host key in the chart or in a volume.
- wardynd generates an ed25519 key on first boot and persists it into the secret
  store under `wardyn-ssh-host-key` (`loadOrCreateSSHHostKey`,
  [`cmd/wardynd/boot_keys.go`](../cmd/wardynd/boot_keys.go)), through the same `loadOrCreateSecret` path as the signing
  key.
- So the fingerprint a client pins is stable across pod churn with no operator
  action — the same value survived a rolling `helm upgrade` and a full
  scale-to-zero-and-back on the quickstart cluster:

```console
$ curl -s http://127.0.0.1:8080/healthz | jq -c .ssh
{"advertise_addr":"127.0.0.1:2222","enabled":true,"host_key_fingerprint":"SHA256:JEFfrvMMhOTqAMpkJNEqFz3H0hcgoox4swhRkIYIan8"}

$ kubectl -n wardyn logs deploy/wardyn | grep "ssh gateway listening"
INFO wardynd: ssh gateway listening listen=:2222 advertise=127.0.0.1:2222 host_key_fingerprint=SHA256:JEFfrvMMhOTqAMpkJNEqFz3H0hcgoox4swhRkIYIan8
```

- `/healthz` is anonymous, so that fingerprint is publishable to the people who
  will connect — see [SSH.md](SSH.md).
- The dependency runs one way: **the host key is exactly as stable as the age
  key.**
- Persist the age key and clients never see a fingerprint change.
- Lose it
  and the pod crash-loops on the previous section's error before the gateway ever
  listens, so clients get a connection refused, never a silently different host key.
- That is strictly better than the man-in-the-middle warning a re-minted key would
  produce, and why `loadOrCreateSecret`'s fail-closed branch matters here.

### The UI-sandbox gateway: a per-run origin is the production default

- If `uiSandbox.enabled` is on ([deploy/helm/wardyn/README.md](../deploy/helm/wardyn/README.md#ui-sandbox-gateway)),
  set `uiSandbox.originTemplate` (`WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE`) too — the
  documented production default, not an optional extra. With SSO configured the chart refuses to render, and wardynd to boot, without it unless `uiSandbox.acceptSharedOrigin` (`WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN`) accepts the shared origin. Without SSO the chart renders and prints a warning.
- `uiSandbox.ingress` renders the gateway's Ingress: its own host and the wildcard host the template needs.
- Leaving it unset puts every run's relayed app on the SAME browser origin, separated only by a path-scoped
  cookie.
- That shared-origin mode is a published residual
  ([THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) §5 #18), tolerable for a
  single-tenant demo cluster but not for a multi-tenant or production install.
- Setting the template needs wildcard DNS and a wildcard certificate for the
  gateway's hostname (e.g. `*.ui.example.com`).
- It is the one-time cost that buys every run its own origin, with an enter on any other host refused outright.
- Full
  recipe, including the wildcard Ingress, in
  [docs/UI-SANDBOXES.md §4](UI-SANDBOXES.md#4-deployment) and the chart section
  linked above.

### Pre-wrapped images

- A Kubernetes control plane has no image builder, so an image it runs must already carry Wardyn's runner tools.
- Build one `FROM` agent-base, pin it by digest and add it under Images; the control plane checks it on the cluster
  before offering it. The recipe and what the check proves are in
  [deploy/images/README.md](../deploy/images/README.md#pre-wrapped-image).

## Member drives, team drives and user drives on Kubernetes

### Member drives

- A **member drive** is a drive a person creates for themselves from New Run, with `POST /api/v1/me/drives`.
- It mounts at `/home/agent/drives/<name-slug>`. Deleting it deletes its files.
- It is off by default. Admin drives and their grants are unchanged.

**Turn it on.**

1. Set `storage.user_drive.member_create` in the workspace providers (`PUT /api/v1/workspace-providers`): `enabled: true`, `max_per_person` (1 to 20), and `size_mib` on Kubernetes.
2. On Kubernetes, set the chart's `drives.enabled=true` and `drives.reclaim.enabled=true` (see below).
3. Create a drive as a signed-in person. Creation answers 422 `member_drive_delete_unavailable` until the server can delete what it would create.

| Setting | What it does |
| --- | --- |
| `max_per_person` | The most drives one person holds. Creation past it is refused |
| `size_mib` | The claim size on Kubernetes. It must be 0 on Docker, which has no byte cap |
| `storage_class` | The claim's StorageClass on Kubernetes. Empty is the cluster default |
| profile `deny_member_drives` | A governance profile refuses creation for its people. A person can still delete a drive they have |
| `keep_main_drive` | Lets a run keep its work folder as its person's drive (`keep_work_folder` on the run). Off by default |
| `team_drives` | Lets a person make a team drive shared with their governance unit and the units below it. Needs `storage.user_drive.team_drives` and Docker. Off by default |
| `no_agent_config` | Stops every run taking agent config from a drive (`agent_config`), refused `422` `drive_agent_config_off`. Read at create and at a queued start, not on move or revive. Off by default |

**What differs by substrate.**

| | Docker | Kubernetes |
| --- | --- | --- |
| Object | A named volume, `wardyn-drive-<drive-id-hex>-<home>` | A claim with the same name |
| Size | **No byte cap.** One person can fill the daemon's disk. Bound the count with `max_per_person` and watch the disk | `size_mib` is the claim request. The StorageClass decides if it is enforced |
| Delete | Needs nothing beyond daemon access | Needs `drives.reclaim.enabled`, which adds `delete` on `persistentvolumeclaims` to the Role |
| Without it | Not applicable | Creation is refused: 422 `member_drive_delete_unavailable` |

- Turning on `drives.reclaim.enabled` lets a compromised wardynd delete any claim in the runs namespace.
- That is already true of the admin reclaim verb. Read the chart's `drives.reclaim` comment first.
- A person's own runner never mounts a member drive. The volume would sit on that person's laptop, out of the server's reach.

**A delete that did not finish.**

- A delete whose answer is not a confirmed delete keeps the drive deleting once the call to the runner was made: a daemon or API error, the 30-second time-out, or an unknown reply. No run attaches it, and it counts toward `max_per_person`. The answer is 503 `member_drive_delete_failed`, and a Kubernetes claim that is already terminating answers the same. A 503 before that call gives the drive back, and the list does not show it as deleting.
- The person sees the drive as Deleting on New Run and in `GET /api/v1/me/drives` (`unavailable_reason: deleting`), and no run attaches it. The member drives list (`GET /api/v1/drives/member`, `wardyn drive member list`) shows it with `deleting: true` and its `object`.
- The kept work folder of a run that ended before it started is left the same way if the server stops before deleting it.
- On Docker and Kubernetes the server retries it about every five minutes, from one replica, until the volume or claim is confirmed gone. In a cluster with servers of both targets, a drive of one target is retried only while a server of that target holds the lease. Each attempt writes `drive.member.delete` with `by: retry_sweep`. The person can also press Delete again a minute after the last try: the owner's `DELETE /api/v1/me/drives/{id}`, or a super admin's `DELETE /api/v1/drives/member/{id}` (`wardyn drive member delete <id> --yes`). Sooner, the answer is 409 `member_drive_busy`. Every try that takes the delete over writes `drive.member.delete`; a 409 `member_drive_busy` writes none.
- A disk drive kept on a Mac waits for its Mac instead, and the delete finishes when the Mac reconnects.
- If the retry keeps failing on Docker, check that `docker volume inspect --format '{{ index .Labels "wardyn.drive" }}' <object>` prints the drive's id. Remove the volume with `docker volume rm <object>`, never `-f`: Docker refuses a volume a container still uses, and that refusal is the check that no run holds it. Then delete the drive again: a super admin's delete answers `already_absent`, the owner's answers 204, and the record goes.
- On Kubernetes, wait until the claim has finished terminating, then delete the drive again.

**Keep a run's work folder.**

- With `keep_main_drive: true`, a run that asks for `keep_work_folder` gets a member drive, named after the run, mounted at `/home/agent/work` in place of scratch.
- Only the work folder is kept. The home folder, agent settings and `/tmp` are not.
- The drive belongs to the person who launched the run. It counts toward `max_per_person`, is refused at the limit, and stays until that person deletes it.
- **Whatever an agent leaves in the work folder comes back when a later run attaches the drive**, including a planted script or a token written to a file.
- On Docker the drive has no byte cap, so the run's disk size no longer bounds the work folder. The catalogue reports `enforcement: none`.
- Refused with 422 `keep_work_folder_disabled` while member drives or `keep_main_drive` are off. Creation is audited as `drive.member.create` with `from_run`.
- My drives marks the drive with the run it was kept from (`kept_from_run`).

**List and delete as an admin** (super admin).

- `GET /api/v1/drives/member` lists every person's drives with owner, object and state. `wardyn drive member list` does the same. `GET /drives` does not list them.
- `DELETE /api/v1/drives/member/{id}` deletes one and its files. `wardyn drive member delete <id> --yes` does the same. A team drive's files are shared by its unit, so deleting one removes them for everyone there; the `TEAM` column of `wardyn drive member list` names the unit.
- A disk drive kept on a Mac is the exception, because that Mac deletes the image. While the Mac can't be reached, the answer is `202` with outcome `deferred` and the delete waits for the Mac. If the Mac is no longer registered, the outcome is `record_only`: only the record goes and the image stays on that Mac.
- A person deletes their own with `DELETE /api/v1/me/drives/{id}`.
- Every attempt is audited as `drive.member.delete`, with `by` set to `owner` or `admin`.

**Filling a drive from a repository.**

- `POST /api/v1/me/drives/{id}/seed` with `{workspace_id, repo, ref?, into?}` fills the caller's own Docker volume or cluster volume drive from a GitHub repository of that workspace (#1110). The answer is `202` with `{run_id, target}`.
- It is the person's own exec run. The run clones with their own GitHub token, and the workspace's required integrations apply as for any run of that workspace.
- The organisation's policy must pair a GitHub token secret for github.com, and an own-token row must decide it.
- When secret names are restricted, an admin allows the person, group or type the `secret` capability on the pairing's shared secret name. That also lets them pair the shared token in their own runs for any repository no own-token row decides. A person who stores a secret of that name themselves needs no grant. The capability bites only where the organisation restricts secret names.
- A pairing that requires approval makes the fill wait for that approval.
- The drive gets a shallow (depth 1) checkout of the run's branch `wardyn/<run-id>/work`. The run's log line names the commit.
- A folder that holds files is refused, unless `into` names an empty or absent sub-folder. `lost+found` at the drive's top is ignored.
- The drive is checked for other runs when the fill is asked for, not held after that. A fill never replaces a file another run writes to the folder meanwhile.
  - When it sees such a file, it ends with exit code 8, and its output says nothing was copied or lists what was left out. Fill again into an empty folder.
  - It looks before it moves the clone into place, and afterwards only for names it could not move. A file added in between under another name stays beside the clone, and the fill reports success. Keep other runs off the drive until the fill ends.
- A repository with a top-level `.wardyn-fill` is refused with exit code 9: the fill uses that name itself.
- Only the named repository is cloned. The workspace's folders and its other repositories stay out of the run.
- Refused before any run: no own token or pairing, a run that holds the drive, a run of the person starting, a drive kind or repository this does not cover, and `drive_seed_no_capacity`. A fill never waits in a pool queue, so a capped pool, or one whose runners are all busy, refuses it.
- Every request from the drive decision on is audited as `drive.seed`. `accepted` means the run was created and is starting. The run's own end says whether the drive was filled.

**A delete refused as in use.**

- A run holds the drive: 409 `member_drive_in_use`. Wait for the run or end it.
- Docker also refuses while a **kept** run's stopped container still references the volume. That lasts up to `WARDYN_ENDED_RUN_GRACE` (7 days by default). Delete that run to free it.

**A person who leaves.**

- A SCIM purge **lists** the person's drives, by name, in `person.deprovision`, and `GET /scim/status` shows them. It deletes nothing.
- Delete each with `DELETE /api/v1/drives/member/{id}`, or erase the person with the `member_drives` scope of `POST /api/v1/people/{principal}/erasure`.
- The erasure deletes the same way a delete does and fails the scope, naming the drive, if one is in use. Retry once the run ends.
- A team drive's files are kept by design: they belong to the drive's groups and portals, so erasing or deprovisioning a person does not remove what their agents wrote to a team drive. See "Team drives".

**Orphans.**

- A drive deleted while a run was launching against it can leave an object with no row. Find it by the `wardyn.drive` label and remove it by hand, as in "User drives on Docker".
- Nothing sweeps these for you.

**No downgrade.**

- Member drives live in `user_drives` rows with an owner. An older wardynd would list them in `GET /drives` and let a super admin edit or delete the row without the volume.
- Migrations are forward-only; see "Upgrades".

### Team drives

- A **team drive** is an admin drive that gives the groups it is allocated to **one shared folder**, and each allocated issuer portal a folder of its own, instead of one folder per person.
- It is off by default. Turn it on with `storage.user_drive.team_drives: true` in the workspace providers (`PUT /api/v1/workspace-providers`).
- With the switch off, `team: true` on a drive write answers 422, and a drive already marked team resolves per person for a group allocation, as every drive did before. A portal allocation is refused instead and mounts nothing.

**Make one** (super admin).

1. `POST /api/v1/drives` with `team: true` on a `host_path`, `k8s_pvc_static` or `docker_volume` drive. A `k8s_pvc` claim mounts in one pod at a time, so it is refused.
2. Allocate it to groups with `POST /api/v1/drives/grants`, `subject_type: group`, or to an issuer portal (below). The allowed recipients are groups and eligible issuer portals. Any other subject type, and `home_override`, are refused.
3. An allocation is **read-only** unless it sets `members_can_write: true`, which needs a writable drive. Only a super admin may set it; the security-admin tier allocates read-only to groups. A portal allocation needs a super admin even when read-only.

**What a member's run sees** (a group allocation).

- The folder mounts at `/home/agent/shared/<name-slug>`, read-only unless the allocation says `members_can_write`. A run asking to write a read-only one is refused.
- Its home segment is `t-` plus 20 hex characters, derived from the drive id: `<host_root>/t-…` on `host_path` (create that directory; Wardyn never creates one on a share) and a claim or volume named `wardyn-drive-<drive-id-hex>-<home>` (`id` scheme; under `slug` the drive's name-slug stands in for the id, see `object_scheme`) with that home. `POST /api/v1/drives/preview` for any group member prints it.
- For a group allocation, people outside the allocated groups never get the mount.
- A team drive in a host folder also mounts in a macOS VM, shared at the same `/Users/agent/shared/<name-slug>`, read-only as allocated; a runner that predates drives refuses the run at create.
- `GET /api/v1/me/drives` marks the row `team: true` and lists in `shared_with` the caller's own groups that carry the allocation, never anyone else's.
- Every run's mount writes `run.drive.mount` with `team: true` and `mounted_by`, the person whose run mounted it.

**Allocated to an issuer portal** (super admin).

- Send `POST /api/v1/drives/grants` with `subject_type: portal`, the portal's id as `subject` and `additional: true`. The portal must be registered with its own identity issuer and not revoked. The drive must be `docker_volume` or `k8s_pvc_static` with no second place. A security admin is refused.
- On `k8s_pvc_static`, create the claim named by the allocation response's `object_name` before the first run: a missing static claim is a refusal, not a create. A `docker_volume` folder is made on first use.
- The allocation does not mount the drive by itself. To mount it, include its id in the run's drives list. Once mounted, other issuer portals cannot reach that run (`portal_run_scope`), even if the allocation is removed or the creating portal is revoked.
- A queued run starts with no wider mode than it was admitted with, and read-only when none was recorded.
- While a portal holds the drive, an edit that would stop it being a team drive answers 409, and one that adds a second place or moves it off those two backends answers 422. Nothing is written; remove the portal's allocation first.

**Made by a person.**

- With `member_create.team_drives: true` and `storage.user_drive.team_drives: true`, `POST /api/v1/me/drives` with `team: true` makes a team drive that belongs to the person's governance unit.
- Everyone in that unit, or a unit below it, sees one shared folder at `/home/agent/shared/<name-slug>`. It is read-only for everyone but the person who made it until a super admin sends `PUT /api/v1/drives/member/{id}/team` with `members_can_write: true`.
- If write access is off when Wardyn checks the drive before dispatch, a run that would mount the folder writable fails, with `reason` `read_only` on its `run.create` row; it is never started read-only in its place. A run whose check cannot read the drive fails too. Launch it again to mount the folder read-only. A run that has already passed that check keeps the mount it was granted.
- It is a Docker volume on the server's own Docker host, so it serves runs on that host only. Kubernetes and Mac disk drives are refused with 422 `member_team_drive_unsupported`.
- A person in no unit, or in Default, is refused with 422 `member_team_drive_no_unit`. Deleting the unit leaves the drive to the person who made it.
- It counts toward that person's `max_per_person`, and only they or a super admin delete it. Erasing the person keeps it: the scope reports it under `kept_team_drives`, and the record keeps their subject until a super admin deletes the drive. A team drive whose delete the person had already started is deleted instead.
- Turn the switch on only once every server runs this version: an older server deleting the drive removes its record and leaves the shared volume behind.

**Before you upgrade.** Turning on `storage.user_drive.team_drives` shares folders between people. Members of the allocated groups share the team folder. Each allocated issuer portal has a separate folder for the people who mount the drive through that portal. Anyone with access to a folder can read files another person left there. One person's agent can read, and if the allocation is writable run, what another person's agent wrote there, which is cross-person injection, and any secret an agent writes there is visible to everyone who shares that folder. The switch is off by default; a team drive is admin-made and allocated to groups or eligible issuer portals, read-only unless a super admin sets `members_can_write` on a writable drive, and every mount's audit row names the person who mounted it.

**Security.** One person's agent reads, and with `members_can_write` may run, files another person's agent wrote there. Any secret an agent writes there is visible to everyone who shares that folder. Keep allocations read-only unless they need a shared working area.

**What differs by backend.**

- `docker_volume`: the volume lives on **one Docker host**. Runs on another host see a different, empty folder. `GET /drives` marks such a drive `single_host: true`.
- `host_path`: one folder on the operator's tree. It is shared across hosts only if the operator's mount is.
- `k8s_pvc_static`: the claim you pre-create. It is shared across nodes only if its access mode is `ReadWriteMany`.

**Changing and removing.**

- `team` cannot change while the drive is allocated (409). Remove the allocations first.
- A person's reclaim (`POST /api/v1/drives/{id}/reclaim`, a leaver's cleanup) refuses a team drive (422): a team drive's files belong to its groups and portals and are not reclaimed per person. A person's erasure never touches one either. Remove the folder on the substrate, as for any drive, once nobody needs it.
- A team drive's files are kept by design: they belong to the drive's groups and portals, so erasing or deprovisioning a person does not remove what their agents wrote to a team drive.

### User drives on Kubernetes

- A **user drive** is per-person storage a run mounts at `/home/agent/drive`.
- On
  this substrate it is always a PersistentVolumeClaim — a pod cannot bind a host
  path, and Pod Security Standards forbids `hostPath` at Baseline and Restricted
  alike, so no drive backend offers one.
- As on Docker, `storage.user_drive.disabled`
  is answered identically by all three surfaces — launch 422, `POST /drives/preview`
  the same 422, and `GET /me` no allocation.
- So the console never offers a claim this deployment will not bind (see "Turning drives OFF deployment-wide").
- **Two backends, two lifecycles.**
  - A **managed** drive (`k8s_pvc`) is one claim per person. A drive registered from migration `0067` onward
    (`object_scheme: id`) names it `wardyn-drive-<drive-id-hex>-<home>`. An older `slug` drive names it
    `wardyn-drive-<drive-slug>-<home>` (`<drive-slug>` = the drive's name lowercased, every run of characters outside
    `a-z0-9` folded to one `-`, at most 40 characters). See "Legacy rows keep their old object name, permanently" below.
  - It is created by wardynd on the first run that mounts
    it:
    - `accessModes: [ReadWriteOnce]`, the allocation as
      `resources.requests.storage`, and the drive's own storage class when it has one
      (empty = the cluster default).
  - A **share** (`k8s_pvc_static`) is a claim an admin
    provisioned — typically over an NFS/SMB export — and wardynd only ever looks it
    up by name.
  - A missing one fails the run with *"your drive's volume is not
    provisioned on this cluster"* rather than being invented as an empty volume where
    somebody's files were meant to be.
- **`home_template` on a `k8s_pvc_static` share.**
  - The claim you provision is yours, but its NAME is minted by Wardyn exactly as for a managed drive.
  - So `hash` is allowed here and is the recommended template.
  - Run the preview
    endpoint for a member to get the exact claim name to pre-create, and nothing
    about that member's identity is published in it.
  - `email_local` is refused on
    this backend for the same reason it is refused on a managed one — two
    addresses that share the part before the `@` would be allocated ONE claim.
  - `sub` remains available for operators who need to recognise the claims they
    pre-provision by sight.
  - Stamping `wardyn.subject=<the preview's subject
    digest>` on a claim you pre-create makes the runner refuse to bind it for
    anyone else.
- **RBAC is two verbs.**
  - `drives.enabled=true` (renamed from `userDrives.enabled`
    in 0.8) adds exactly
    `persistentvolumeclaims: ["get","create"]` to the namespaced runner Role
    ([`deploy/helm/wardyn/templates/rbac.yaml`](../deploy/helm/wardyn/templates/rbac.yaml)): `get` because a claim is always
    resolved by name first, and is all a share ever needs; `create` for a managed
    drive's first use.
  - Leave it on for **any** drive at all.
  - With it off, EVERY
    drive's run fails at dispatch — the lookup is the first call a drive makes and a
    share makes no other — and the run's failure hint names the switch.
  - Both the Get
    and the Create map their 403 onto that one refusal, because the apiserver's own
    "cannot get resource" text names nothing an operator can flip.
  - A 403 has a second
    cause that no status code distinguishes from the first and that takes the
    opposite remedy — a namespace `ResourceQuota` refusing the claim.
  - So wardynd
    picks which of the two the hint names, on the `exceeded quota` substring the
    quota admission plugin always emits.
  - A hint naming `ResourceQuota` means the
    quota, and RBAC is not the problem.
- **The failure hint does not quote the apiserver, and the daemon log does.**
  - A raw
    403 reads `User "system:serviceaccount:<ns>:<sa>" cannot get resource ...`, and a
    run's failure hint is read by the member whose run failed — so the hint carries
    the claim name and one remedy, and nothing that names this cluster.
  - The
    apiserver's own sentence goes to the daemon log instead, with the verb, the
    claim, the namespace, the drive id and the refusal verbatim; grep it for `the
    apiserver refused a drive claim`.
  - The claim name appears in both halves, so a
    member's report of a failed run joins to the full text without anybody having
    been handed the runs namespace or the runner's ServiceAccount name.

> [!WARNING]
> **Renaming a `slug` drive leaves its old claims behind, and Wardyn will not clean that up. Renaming an `id` drive
> does not.**

- Check the drive's scheme first: `GET /api/v1/drives` returns each drive's `object_scheme`.
- An `id` drive (every drive registered from migration `0067` onward) names its claims by the drive's id,
  `wardyn-drive-<drive-id-hex>-<home>`.
  - A rename changes nothing about them. The claims in use before the rename are the claims in use after it.
  - No claim of an `id` drive becomes an orphan through a rename. Never reclaim one because of a rename.
- A `slug` drive folds its NAME into its claim names, `wardyn-drive-<drive-slug>-<home>`.
  - A rename that folds to a different slug (the API asks for `?confirm=rehome`, below) changes the name every
    FUTURE claim is created under.
  - The claims already provisioned keep their old names, keep the member data in them, and are never looked up again.
  - The next run for each person provisions a fresh, empty claim under the new name.
- Nothing deletes the old ones, on purpose.
- No run path, teardown or sweep can reach a claim — the
  only delete in the product is the operator's explicit reclaim — and a rename
  must never be able to destroy storage.
- The `wardyn.drive` label carries the drive's row **id**
  rather than its name, so every claim of the drive stays findable:

```sh
kubectl -n <runsNamespace> get pvc -l wardyn.drive=<drive-id>
```

- Before you treat any claim in that list as left behind, work out the claim each current home resolves to: the
  drive's `object_scheme`, its current slug for a `slug` drive, and each allocation's home.
- Only a claim that no current home resolves to can be left behind: after a `slug` drive's rename, a backend or home
  template change, or a lost `slug` drive re-created as `id`. A pod started before the change can still be writing to
  it, so an allocation lookup alone never settles it.
- To move its data and reclaim it:
  1. Stop the person's runs on that drive and wait for them to end.
  2. Record the old claim, and check that no pod refers to it. This prints `CLEAR` only when the claim was read
     with `wardyn.managed=true`, this drive's id and the person's `<home>`, its UID and version were written to
     `claim.precondition`, the pod list was read, and no pod names the claim:

     ```sh
     set -- $(kubectl -n <runsNamespace> get pvc <old claim> -o jsonpath='{.metadata.uid} {.metadata.resourceVersion} {.metadata.labels.wardyn\.managed} {.metadata.labels.wardyn\.drive} {.metadata.labels.wardyn\.home}') &&
       [ "$#" = 5 ] && [ "$3" = true ] && [ "$4" = '<drive-id>' ] && [ "$5" = '<home>' ] &&
       printf '{"kind":"DeleteOptions","apiVersion":"v1","preconditions":{"uid":"%s","resourceVersion":"%s"}}\n' "$1" "$2" > claim.precondition &&
       pods=$(kubectl -n <runsNamespace> get pods -o jsonpath='{range .items[*]}{range .spec.volumes[*]}{.persistentVolumeClaim.claimName}{"\n"}{end}{end}') &&
       ! printf '%s\n' "$pods" | grep -Fxq '<old claim>' && echo CLEAR
     ```

     - If it does not print `CLEAR`, stop and keep the claim. A finished pod that still names the claim counts too.
     - If the old claim carries `wardyn.subject` (`kubectl -n <runsNamespace> get pvc <old claim> -o
       jsonpath='{.metadata.labels.wardyn\.subject}'`), it must equal the current claim's. A different value means
       it is another person's claim: stop.
  3. If the current claim already holds files from a run since the rename, settle with the person which files win
     before you copy. Never copy over it blind.
  4. Copy the old claim's data into the current claim (`kubectl cp`, or a snapshot restore), and check the copy
     against the old claim while both are still quiet.
  5. Rerun the pod check, then delete the claim on the condition that it is still the object step 2 recorded:

     ```sh
     pods=$(kubectl -n <runsNamespace> get pods -o jsonpath='{range .items[*]}{range .spec.volumes[*]}{.persistentVolumeClaim.claimName}{"\n"}{end}{end}') &&
       ! printf '%s\n' "$pods" | grep -Fxq '<old claim>' &&
       kubectl delete --raw /api/v1/namespaces/<runsNamespace>/persistentvolumeclaims/<old claim> -f claim.precondition
     ```

     - The delete carries the recorded UID and resource version as preconditions. A claim that was replaced or
       changed since step 2 is refused with a conflict and nothing is deleted. Stop and keep it then.
- Reclaim the old claim only when every step holds. If anything is uncertain, keep it.
- The cheap alternative is not renaming a `slug` drive that has claims.

> [!WARNING]
> **The API refuses the edit until you confirm it.**

- An
  identity-affecting `PUT /api/v1/drives/{id}` on a drive that already has
  allocations answers **`409`** (`driveRehomeGuard`), naming what changes and how
  many allocations move:
  - *"this drive is allocated to N subjects and this change
    re-homes them: name "old" → "new". … re-send as PUT
    /drives/{id}?confirm=rehome."*
- Five fields count as identity-affecting — `backend`, `home_template`, `host_root`,
  - a `name` that folds to a **different
    slug**
    - (A purely cosmetic rename that folds to the same slug is not refused,
      and neither is any edit to a drive nothing is allocated from.)
    - (On an
      `object_scheme: id` drive a rename never counts at all, because the drive's
      name plays no part in that scheme's minted name.)
  - and `object_scheme` itself
    (see "Legacy rows keep their old object name, permanently" below).
- The 409 and the confirmation apply only to a change that moves an allocation's storage object.
  - A person's or group's allocation of an ordinary drive moves on any of the five.
  - A group's allocation of a team drive moves on `backend`, on `host_root` for a host path only, and on a rename or `object_scheme` change only where some place of the drive is not a host path. A `home_template` change never moves it.
  - A portal's allocation moves on `backend` only.
  - A change that moves none is written without confirmation, and its audit row has `rehomed` false.
- Changing `team` is refused 409 while any allocation (group, person or portal) holds the drive, whatever else the request carries. Remove the allocations first.
- An edit is refused 409 `user_drive_stale`, confirmed or not, when another edit of the drive was written after this one was checked. Read the drive again before you send the change again.
- To tie a confirmation to its warning, send the `409`'s `drive_updated_at` as `expected_updated_at` in the body, as the console does. A drive saved or deleted since is refused `user_drive_stale`.
- An allocation written while the drive's `team` or write setting changes and the changed rule invalidates that allocation answers 409 `user_drive_grant_conflict`. Read the drive and send the allocation again.

Plan the data move first (the `kubectl cp` / snapshot restore above), then confirm:

- In the console, the drive editor shows the `409` in a dialog. **Save drive** in that dialog sends the change with the confirmation.
- Over the API, re-send the request with `?confirm=rehome`:

```sh
curl -fsS -X PUT "$WARDYN_URL/api/v1/drives/<drive-id>?confirm=rehome" \
  -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' --data @drive.json
```

- A confirmed move is refused 409 `user_drive_allocated_conflict` when the drive's number of allocations, or of portal allocations, changed after they were counted. The check compares counts, not names: one person's allocation swapped for another's passes. Send the change without the confirmation to see what moves now.
- The
  resulting `drive.write` audit row carries **`rehomed: true`**, so an auditor can
  tell a storage re-point from a cosmetic edit after the fact
  ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).
- Treat the rename field as an operator
  action with a runbook, not a label edit.

> [!NOTE]
> **An existing claim's SHAPE is reused as it is, and logged rather than
> enforced.**

- A managed claim is looked up by name and mounted whatever its spec
  says.
- If its shape disagrees with the drive row — a different storage class, a
  different `requests.storage`, an access mode that is not `ReadWriteOnce` —
  wardynd logs one warning naming the claim and every disagreement.
- wardynd mounts it
  anyway.
- That is deliberate: the claim is the member's data, a PVC request cannot
  be shrunk, and refusing the run would mean an admin editing an allocation in the
  console breaks every existing member's runs.
- Grep the daemon log for `disagrees
  with the drive` when a console size and a pod's actual volume do not match.

> [!NOTE]
> **A LOWERED CEILING IS DRIFT, and drift is a warning.**

- A managed claim's
  `requests.storage` is the size the drive resolved to on the run that first
  provisioned it.
- Lower `storage.user_drive.max_size_mib` (or a profile's
  `max_drive_size_mib`) afterwards and the resolver clamps the number from the
  next run onward.
- So the claim now asks for more than the drive says, and that
  disagreement is reported by the same warning as any other: *"disagrees with the
  drive"*, naming the claim and `request is 10Gi, the drive's allocation is 2048
  MiB`.
- Nothing shrinks and nothing is refused.
- **A PVC request cannot be reduced
  in place**, no run path may delete a claim (the only delete is the operator's
  explicit reclaim).
- And refusing the run would mean an admin editing a ceiling breaks every existing member's runs.
- So the
  product's answer to a lowered ceiling is a smaller number on the next
  allocation, plus this warning on the claims that predate it.
- To actually reclaim
  the space, plan the data move (the `kubectl cp` / snapshot recipes above) and
  re-provision.

> [!WARNING]
> **Two states are refusals, not warnings.**

- A claim that is **Terminating** fails
  the run outright: a pod mounting a claim under deletion never schedules, and
  re-creating it under the same name would undo the reclaim somebody is in the
  middle of.
- So does a claim whose IDENTITY labels are not this run's — a managed
  claim whose `wardyn.drive` or `wardyn.home` names a different pair, or whose
  `wardyn.subject` names a different person
- (That third label is checked only when it is PRESENT, so claims stamped before it
  existed still mount.)
- Or a share
  whose claim turns out to carry `wardyn.managed=true` (i.e. it is one person's
  managed drive, not an admin's share).

> [!WARNING]
> **Legacy rows keep their old object name, permanently — and only they carry
> this collision.**

- A drive's `object_scheme` (migration `0067`) decides which
  half of the minted name carries the drive: `slug` — every drive registered
  before `0067` shipped, forever,
  - since neither substrate can rename a storage
    object and Wardyn will not copy bytes between an old object and a new one to
    "fix" a row in place —
  - folds the drive's NAME to a DNS-1123 fragment
    (`types.DriveSlug`) at a VARIABLE offset before `<home>`,
  - and that is the
    collision the object name cannot rule out: `wardyn-drive-<drive-slug>-<home>`
    joins two variable-width fields with the separator both of them admit,
  - so
    drive `eng` + home `us-bob` and drive `eng-us` + home `bob` resolve to the
    same claim name.
- Wardyn holds no `delete` verb and cannot repair the
  collision, so it refuses the run rather than mount one member's private drive
  inside another member's agent.
- The fix on a `slug` drive is to rename one of
  the two drives (see the rename caveat above) or to give the colliding people
  distinct home names.
- Every drive registered from `0067` onward is minted
  `id` instead — `wardyn-drive-<drive-id-hex>-<home>` — and the id is
  always exactly 32 lowercase hex characters.
- So `<home>` starts at a FIXED
  offset no drive name or home override can move.
- This whole collision does not
  exist for an `id`-scheme drive, by construction rather than by convention.
- `GET /api/v1/drives` returns each drive's `object_scheme` (`slug` or `id`).
- A database that no longer holds a `slug` drive cannot get it back: `wardyn drive set` re-creates it as `id`, so its homes get new, empty objects and the old ones are left unused. `set` warns for each such drive.

> [!NOTE]
> Both refusals also cover the loser of a create race.

- Two first runs can collide
  inside the lookup→create window, and the loser's create comes back
  `AlreadyExists`.
- It re-reads the claim that won rather than mounting on the strength of the name,
  so the identity and Terminating answers are the same ones, one moment later.
- If the winning claim has been deleted again by the time the loser looks — a
  reclaim landing mid-dispatch — the run is refused with:
  - *"your drive's volume claim was deleted while your run was starting"*,
- And starting it again is the whole remedy: nothing re-creates a claim somebody is reclaiming.

> [!WARNING]
> **Restoring a managed claim by hand: it must carry the labels.**

- Unlike Docker, a
  label-less claim is FOREIGN here (`driveClaimIdentity`).
- A claim you create
  yourself under a member's name — from a snapshot, or to move data after a
  rename — needs `wardyn.managed=true`, `wardyn.drive=<drive-id>` and
  `wardyn.home=<home>`.
- It also needs `wardyn.subject` when the claim it replaces had one. Copy the value from the backup's label record,
  or from the old claim when you move data after a rename. Never work out a value from whoever holds the
  allocation now: that label is what lets the runner refuse the claim to anyone but its owner.
- Leave `wardyn.subject` off only when the source never had it, and before any run mounts that claim, confirm with
  the allocation list and with the person that the drive and home belong to the person whose files it holds.
- Without the three labels every run on it fails as
  *"drive: your drive's volume is not the one allocated to you — ask an admin"*.

> [!NOTE]
> **The member's hint carries no evidence, and the daemon log carries all of it.**

- The run's failure hint is read by the person whose run failed, and the label
  comparison names a claim, a namespace and — for `wardyn.subject` — a digest of
  *another* person.
- Grep the daemon log for `a drive claim is not this run's` for the claim, the namespace, the deciding label and both values; the unprovisioned
  share is the same split, under `a share drive's claim is not provisioned`.

> [!WARNING]
> **`ReadWriteOnce` binds a volume to one NODE — not to one pod, and nothing
> schedules around it.**

- A managed drive is provisioned RWO, which permits any
  number of pods to mount it *as long as they land on the same node*
  ([Kubernetes: access modes](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#access-modes)
  — for one-pod-at-a-time you need `ReadWriteOncePod`).
- kube-scheduler enforces
  only that stricter mode: its `volumerestrictions` plugin has an
  `ErrReasonReadWriteOncePodConflict` and **no ReadWriteOnce equivalent**.
- So a
  person's second concurrent run is not co-located and is not held back — it is
  scheduled like any other pod, and then one of three things happens:
  - **Same node** (or a bound PV whose node affinity pins the scheduler there, which
    is what a topology-aware CSI provisioner sets): it mounts, and two sandboxes
    write one home concurrently. Correctness is then the agents' problem, not
    Kubernetes'.
  - **Different node:** the pod is *scheduled* and stalls in `ContainerCreating`
    while the attach-detach controller waits for a detach that is not coming.
    - The
      evidence is a `FailedAttachVolume` **warning event on the pod**, naming the
      pod(s) already using the volume — `kubectl -n <runsNamespace> describe pod
      <pod>` is where to read it.
    - wardynd's failure hint does **not** carry this: the
      hint is read from the `PodScheduled` condition, which is `True` here, so the
      run reports the bare dispatch-wait timeout.
  - **Node affinity excludes every candidate:** the pod stays Pending with
    `node(s) didn't match PersistentVolume's node affinity`, which *does* land in
    `PodScheduled` and therefore *does* reach the run's failure hint.
- `0/N nodes are available: pod has unbound immediate PersistentVolumeClaims` is a
  **different failure and does not describe any of the above**.
- The scheduler
  emits it in PreFilter for claims that never bound at all: a storage class with no
  provisioner, or no default class on the cluster for a drive that names none.
- If members routinely run several sandboxes at once, provision the drive's
  class as `ReadWriteMany` storage and pre-create the claims as a
  `k8s_pvc_static` share.
- Wardyn's managed backend does not offer RWX, because a
  concurrently-written shared home is a data-loss shape, not a feature.

> [!NOTE]
> **Backup.** A drive is *not* in `pg_dump` — the database holds the drive rows and
> the allocations, never the bytes.

- Back the volumes up the way the cluster already
  backs up claims: a `VolumeSnapshotClass` snapshot per claim, or
  `kubectl -n <ns> cp <pod>:/home/agent/drive <dest>` from a pod that mounts one.
- Record each claim's name and labels with its backup, `wardyn.subject` included:
  `kubectl -n <ns> get pvc <claim> -o jsonpath='{.metadata.labels}' > <claim>.labels.json`.
  A restore puts back the same name and the same labels.
- A
  share is backed up by whoever owns the export, not by Wardyn.

> [!NOTE]
> **Offboarding — the reclaim command.** Deleting the allocation in the console is
> the product-side half and it deletes no data.

- Reclaiming the storage is one
  deliberate command, by hand:

```sh
kubectl delete --raw /api/v1/namespaces/<runsNamespace>/persistentvolumeclaims/<the claim> -f claim.precondition
```

- `<the claim>` is the one the departed person's home resolves to: `wardyn-drive-<drive-id-hex>-<home>` on an `id`
  drive, `wardyn-drive-<drive-slug>-<home>` on a `slug` drive (see the rename caveat above).
- Prefer the product's own verb below: it checks the claim against the departed person's own subject. By hand, two
  people can resolve to one home, so a matching drive and home do not prove the claim is theirs.
- Before you run it by hand, check that the person's runs have ended. Then run step 2 of the rename caveat above for
  `<the claim>` and the departed person's home: it writes `claim.precondition` and prints `CLEAR`.
- Then check the claim's `wardyn.subject` is the departed person's digest. The digest is the first 20 hex characters
  of the sha256 of their home subject in lower case (`home_subject` on `POST /drives/preview`, else their sign-in
  subject): `printf %s '<subject in lower case>' | sha256sum | cut -c1-20`. A different value is another person's
  claim. A claim with no `wardyn.subject` is deleted only when no remaining allocation resolves to its home.
- Rerun the pod check just before the delete. A conflict means the claim changed: keep it. If any of that cannot be
  shown, keep the claim.

- or, when `drives.reclaim.enabled` is set, through the product's own verb
  (`wardyn drive reclaim <drive-id> --subject <sign-in subject> --yes`, super-admin
  only, audited, refused while a pod still mounts the claim) — see "Reclaiming a
  departed person's storage" above.
- **With that value left at its default `false`
  wardynd holds no `delete` verb on claims at all**, so the by-hand command is the
  only path and nothing in the deployment can destroy a claim by accident.
- The drive's `when a person leaves` column records the intent (`retain` or
  `delete`) so the log says what the operator was told to do.
- The console's drive
  preview prints the object name for a principal — paste the sign-in subject
  FIRST.
- On a `hash` drive the name keys on the first claim, and the API's
  `home_subject` says which claim it used (the console does not yet show it).
- The
  claim carries `wardyn.managed`, `wardyn.drive` (the drive's
  row **id**, not its name, so every claim of the drive, including any a `slug` rename left behind, stays findable
  with the `get pvc -l wardyn.drive=<drive-id>` above) and `wardyn.home` labels.
- That is the same
  pair the Docker driver stamps on a managed volume.
- And it carries, deliberately, **no
  `wardyn.run-id`**, so the per-run teardown sweep (a `DeleteCollection` selecting
  on exactly that label) cannot reach it.
- That pair is also what the driver checks
  before it mounts anything: see the two refusals above.

> [!WARNING]
> **Ownership: fsGroup is a MANAGED-claim field, and a share never gets it.**

- A
  pod carrying a **managed** (`k8s_pvc`) drive carries `fsGroup: 1000` (a GROUP id
  — it happens to equal the uid every agent image runs as, but this field can
  never make a volume user-owned) with `fsGroupChangePolicy: OnRootMismatch`.
- `Always` would recursively chown a large drive on every single run.
- That is correct by construction for a managed claim.
- It is provisioned **empty**, it belongs to **one** principal, and a root-owned volume root is unwritable for uid
  1000 — while the control plane must never chown volume state itself.
- A pod carrying a **share** (`k8s_pvc_static`) drive carries **no `fsGroup` at
  all**, deliberately.
- The tempting justification for setting it — that the kubelet does not apply fsGroup to an NFS-type volume — is **false** for the
  upstream CSI NFS driver (`kubernetes-csi/csi-driver-nfs`), which ships
  `fsGroupPolicy: File`.
- File means Kubernetes may use fsGroup to change
  permissions and ownership of the volume *regardless of fstype or access mode*.
- (`ReadWriteOnceWithFSType`, the policy that really is limited to block storage,
  is only the DEFAULT for a driver that declares none.)
- `OnRootMismatch` narrows
  **when**, never **what** — the first run whose export root is not already gid
  1000 walks the volume and re-owns what it finds, which on a share is **other
  people's files**.
- So the gate is on the drive's kind, not on a backend list
  (`applyDriveToPod`, [`internal/runner/k8s/drives.go`](../internal/runner/k8s/drives.go), over
  `types.DriveBackend.Kind`).
- And a backend this binary does not recognise reads as a share and gets no fsGroup either — the fail-closed direction here.
- A share's ownership is therefore **the export's own uid/gid mapping and nothing
  else** — a Wardyn-dedicated export with `all_squash,anonuid=1000,anongid=1000`,
  or per-user `0700` subdirectories.
- That recipe is the mechanism, not a fallback
  for when fsGroup does not fire.
- Expect a read-only mount where an existing
  corporate home is owned by a different uid.

> [!WARNING]
> **gVisor wants `directfs` off for a drive, and today only the NODE FLAG
> delivers it.**

- The Wall (CC2) and Vault (CC3) tiers run the agent pod under a
  RuntimeClass.
- When its handler is `runsc`, gVisor's `directfs` has the gofer
  donate a file descriptor per mount point to the sandbox, which then operates on
  the file directly.
- That is right for a block PVC and wrong for a network-backed
  export — a `k8s_pvc_static` share over NFS/SMB.
- **Turn it off per node.** `--directfs=false` in the runsc shim's own config
  (`/etc/containerd/runsc.toml`, or the `runtimeArgs` a node image bakes in), on
  the nodes that run drive pods.
- This is the whole remedy; there is no working
  per-pod alternative to weigh it against.

> [!WARNING]
> ⚠️ **The per-mount annotation wardynd stamps is currently inert — do not rely
> on it.**

- wardynd sets `dev.gvisor.spec.mount.drive.directfs: "off"` on every drive pod whose resolved handler is `runsc`, and runsc **discards it**.
- A gVisor mount hint is only kept when it carries `share`, `source` *and* `type`
  alongside the option.
- A hint missing any of them is dropped with *"ignoring
  mount annotations for … because of missing required field(s)"*
  ([`runsc/boot/mount_hints.go`](https://github.com/google/gvisor/blob/release-20260824.0/runsc/boot/mount_hints.go),
  `NewPodMountHints`).
- Nor is the name in the key what binds a hint to a mount.
- `FindMount` matches on the mount's **source path**, which for a CSI-provisioned
  claim is a per-pod path the kubelet generates and no static annotation can name
  in advance.
- Completing the annotation is a code change, not a configuration
  one, and this document will not claim it works until it does.
- Separately, and upstream of all of that, containerd forwards `dev.gvisor.*` annotations at all
  only where the node's runsc runtime section carries
  `pod_annotations = ["dev.gvisor.*"]` in `/etc/containerd/config.toml`.
- See
  [gVisor's containerd configuration guide](https://gvisor.dev/docs/user_guide/containerd/configuration/).

> [!WARNING]
> The companion caveat is CACHING, and it cuts the other way.

- runsc serves bind
  mounts `shared` by default (`--file-access-mounts=shared`), revalidating against
  the host because it cannot assume exclusive access.
- An operator who has set `--file-access-mounts=exclusive` for throughput must **not** do so on nodes that run drive pods over a share other writers touch.
- Exclusive mode caches aggressively, and a file another writer changes is not seen.
- A managed
  (`k8s_pvc`) drive is **not** exempt from this.
- RWO makes the volume exclusive to
  a NODE, not to a pod — see the `ReadWriteOnce` paragraph above.
- So two
  concurrent runs by the same person on that node are two sandboxes caching one
  home aggressively and not seeing each other's writes.
- Exclusive mode is safe for managed drives only where a member cannot have two runs on the same node at once.
- See [gVisor's filesystem guide](https://gvisor.dev/docs/user_guide/filesystem/).

> [!NOTE]
> **Size is an allocation, not a limit**, and the product says so in one frozen sentence: *"Wardyn never enforces a drive's size itself. On Kubernetes the size is the volume request and the storage class decides whether it binds — block disks do, network-share provisioners do not. On Docker a managed drive has no byte cap, the same gap disk_mib has. A share is bounded by its own quota. The size you see is the allocation, not a guarantee."*

- The `enforcement` values:
  - `filesystem`: the filesystem itself refuses the write (an XFS project quota).
  - `request`: a scheduling request. A block storage class binds it; a network-share provisioner accepts it and enforces nothing. A managed claim is `request`.
  - `external`: something outside Wardyn binds it, such as a NAS's own quota. A share is `external`.
  - `none`: nothing binds it.
  - `eviction`: the kubelet measures the pod's usage periodically and evicts it once it exceeds the limit. The write itself is never refused.
    - The metered usage includes the agent's `/tmp` and workdir writes, which land in `emptyDir` volumes the kubelet meters.
    - What the agent writes anywhere else is not metered: the rest of `$HOME`, including the toolchain caches, and any authored target outside the workdir. See [the `DiskMiB` gap](operations/kubernetes-known-gaps.md#diskmib-enforced-by-eviction-not-a-quota).
- `disk_mib` uses the same vocabulary: `filesystem` on Docker when the storage driver can enforce a per-container quota, `eviction` on Kubernetes, and `none` on Docker when the driver cannot enforce a quota at all. That `none` covers two outcomes:
  - a driver that takes no size option (`vfs`, `fuse-overlayfs`) runs the request uncapped, with a warning;
  - overlay2 over a non-xfs backing filesystem is handed the option anyway and the daemon refuses the create, so that run fails closed.

## High availability

- `ha.enabled` lets wardynd run two or more replicas on Kubernetes; set `replicas` to
  2 or more yourself (the chart keeps your value, 1 by default).
- A node failure then stops the control plane only when every ready replica was on that
  node: the default anti-affinity prefers separate nodes and does not require them.
- It is one documented switch: the chart sets
  `WARDYN_HA=true`, the daemon skips the single-instance lock, and both refuse every
  configuration that would make a second replica unsafe.
- It is a node-failure
  posture, not a way to scale a busy deployment past one replica's capacity, and it
  is **not zero-downtime upgrades**.
- The Deployment strategy stays `Recreate`, so an
  upgrade stops the old replicas before it starts the new ones.
- With registered runners set `WARDYN_PEER_URL`: [High availability: what a second replica still hits](operations/high-availability.md).

### Turning it on

```
helm upgrade --install wardyn ./deploy/helm/wardyn \
  --set ha.enabled=true --set replicas=2 \
  --set env.WARDYN_RECORDING_STORE=pg \
  --set k8s.enabled=true ... # the Kubernetes runner and its other required values
```

What the switch needs, and refuses to render or boot without:

- **The Kubernetes runner.**
  - The Docker driver's sandbox tracking maps (`agentExecs`,
    `pending`, `mainProc`, `creating` in [`internal/runner/docker/driver.go`](../internal/runner/docker/driver.go)) are
    per-process by design, and a teardown served by a replica that did not create
    the sandbox cannot see them.
  - So a container can survive the kill it was supposed to
    die from.
  - HA is **supported on Kubernetes only**.
  - `WARDYN_HA=true` on any other
    runner exits non-zero at boot, naming the reason; compose pins `container_name`
    and rejects `--scale` outright.
- **A recording store every replica reads.**
  - `WARDYN_RECORDING_STORE` is `pg` or
    `off`.
  - The chart derives `fs` from `persistence.enabled` and `off` without it, so
    an HA install sets `env.WARDYN_RECORDING_STORE=pg` to record.
  - The chart reads the
    key from both `env` and `extraEnv` (`extraEnv` renders after `env` and wins), and
    refuses `fs` from either; it also refuses `persistence.enabled=true`, whose
    ReadWriteOnce volume exists for the per-pod `fs` store.
  - Turning `persistence` off keeps the old claim and its `fs` recordings
    (`helm.sh/resource-policy: keep`); delete it with `kubectl delete pvc`.
    A claim made before 0.9.4 lacks the annotation: run `kubectl annotate pvc
    <fullname>-data helm.sh/resource-policy=keep` before turning `persistence` off.
- **An audit spool on the per-pod `tmp` emptyDir.** The chart renders
  `WARDYN_AUDIT_SPOOL=/tmp/audit-spool.jsonl` and refuses a `WARDYN_AUDIT_SPOOL`
  set in `env` or `extraEnv` anywhere outside `/tmp`.
- **One more database connection per replica for the sweeper leader election.** It
  holds its lock on a connection of its own, outside `pool_max_conns`, so every
  replica elects and is fenced on a pool of any size ([ENV.md](ENV.md),
  `WARDYN_PG_DSN`).
  The sweeps that must run once are split into four families (runs, credentials, audit
  and records), each led by one replica on that connection, and a watchdog gives a family
  up to another replica when every sweep it watches has gone three intervals without a success.
  A sweep that does not stop when its family is given up keeps the family's lock, and the
  family reads as stalled, until the sweep returns; a session the database ends drops the
  lock anyway.
  A run's start locks share two connections per replica: one statement that takes longer than 2 seconds, or an unlock the database refuses, closes that connection and ends every start hold on it, and each of those starts is refused rather than run unfenced.
  A sweep family is fenced against an older replica only while every replica runs this version: an older replica that takes the single sweeper lock after this replica's database session ends does not stop a family sweep still running here, so upgrade with every replica stopped.
- **A PodDisruptionBudget** (`minAvailable: 1`, at two or more replicas) and a preferred **pod anti-affinity**
  across nodes (soft, so a one-node cluster still schedules every replica; an
  `affinity.podAntiAffinity` of your own replaces it).
- **Per-replica limits add up.** `via_org`: 8 GiB a run per replica, reset on
  restart; headers not counted; each open stream can pass it by about one chunk each way.

> [!WARNING]
> `allowMultiReplica` and the `-allow-multi-instance` flag are **removed**, a
> documented clean break.

- A values file that still sets `allowMultiReplica=true` is
  refused at render with a pointer to `ha.enabled`, and the flag is refused at boot
  with a pointer to `WARDYN_HA`.
- An install that set them was running an unsupported
  topology.
- `replicas > 1` without `ha.enabled` is refused too.
- The chart's refusals
  are render-time only (`kubectl scale` bypasses them), which is why the boot
  refusal exists: a Deployment edited by hand to `WARDYN_HA=true` on the Docker
  runner, or with the `fs` store, does not start.
- Without `WARDYN_HA` boot is
  unchanged: one instance, the single-instance lock taken, and a second wardynd
  against the same database refuses to start.
- `GET /setup/status` carries `ha_mode`, `recording_store_shared` and `mask_registry_shared`
  while `WARDYN_HA` is on, and `registered_runners_ha` when runners are enabled
  ([why](operations/high-availability.md#blockers)).
- The last fails when this
  replica's `LISTEN` connection is down or its mask-sync cursor is behind the
  committed generation after one read.
- And while it fails the replica refuses
  recording uploads and new attaches and replaces live output with a placeholder.

### What the replicas share

- Everything here is in Postgres, so a request served by any replica sees the same
  state.
- **the secret-masking registry** (`internal/secretmask`).
  - A value a run was
    given is masked, verbatim, in every artefact Wardyn persists or relays for that
    run, whichever replica serves the request and whether or not any replica
    restarted.
  - **A registry miss fails closed for runs dispatched by 0.8.6.**
    - Dispatch commits each run's *masking manifest* to Postgres before the sandbox
      can see a value:
      - the exact bytes of every rendering the run received (its
        workspace and inspection secrets and its Azure DevOps run token in all three
        renderings, and every run token minted later),
      - sealed under the run owner's
        per-subject `cred` key (tables `run_mask_manifest` and `run_mask_values`;
        destroying that key leaves the rows undecryptable).
    - A restarted or second
      wardynd loads it, so a value rotated after dispatch is still masked.
    - Five doors
      — the recording upload, the live attach, the exec relay, the SSH shell and the
      live output read — answer `503` `mask_state_unavailable` for a run whose manifest
      they cannot prove complete.
    - (See the [reason table](operations/denials.md#every-denial-that-isnt-a-404).)
    - And audit rows of such
      a run carry `"mask_scope":"globals_only"`.
    - **After any restart, a run that predates 0.8.6 has no manifest and is refused at those doors** (attach, SSH
      shell, exec output and recording upload) until it ends; runs dispatched by 0.8.6
      survive restarts.
  - **Since 0.8.6 the registry itself is in Postgres.**
    - A value
      registered at *injection* time (a minted GitHub token, an injected API key) is
      committed to `mask_values` (migration `0124_mask_values`) before the call
      returns.
    - And so is each credential a person's AWS SSO or Azure DevOps sign-in
      registers process-wide (its access and refresh tokens, current and retired).
    - Each is sealed under its owner's `cred` key, and the in-memory maps are every
      replica's cache of that table.
    - This holds at `replicas: 1` too: there is no
      in-memory-only mode, and wardynd refuses to start when it cannot read the table.
    - A registration that cannot be committed fails the call that would hand the
      value out (`503` `mask_state_unavailable`).
    - Replicas read the table by a
      generation cursor (`mask_gen`, taken in the registering transaction, so commit
      order is generation order and a reader has read every generation below the one
      it holds).
    - A consumer about to mask a chunk waits for a read that began after
      the chunk arrived, at most one read per 50 ms per replica.
    - Neither a live
      session's recording (web terminal and SSH shell) nor a batch run's output tail
      holds its source to that rate.
    - The relay, or the runner's copy of the agent's
      output, hands the bytes to the masker without waiting, and everything that
      arrived during one read is masked together after the next.
    - The terminal and
      the agent run at bandwidth, and the recording or tail lags them by about two
      reads.
    - Up to 512 KiB per session or run waits for the masker; past that the
      relay or copy stops reading the sandbox until it drains.
    - `NOTIFY` on
      `wardyn_mask` is only a hint (each replica holds one connection of its own, outside
      `pool_max_conns`, listening for it), so a missed notification costs nothing.
    - With
      Postgres unreachable a live chunk (for a recording, the batch) is replaced by
      `<secret-hidden>`, a recording upload answers `503` and a new attach is refused.
    - An eviction (a deleted
      credential, a value retired past the grace, a run's purge, an erasure) is a
      tombstone whose ciphertext is gone in the same statement.
    - Tombstones are deleted
      an hour later, and a replica away longer reloads the table.
    - The elected sweeper
      leader (`SweeperLeaderLockKey`) deletes a terminal run's `per_run` rows and
      manifest after `api.RunSecretGrace`; every replica's own run-secret sweep drops
      only its cache.
    - A credential with no owner (the operator namespace) has no
      subject key and stays in the registering process; none exists today.
    - A split
      migrator and app role install grants the app role `SELECT, INSERT, UPDATE,
      DELETE` on `mask_values`, `SELECT, UPDATE` on `mask_gen`, `SELECT, INSERT, UPDATE`
      on `mask_owner_erasures` (migration `0134_mask_owner_erasures`) and `DELETE` on
      `run_mask_manifest`.
    - A `mask_copies` erase advances the owner's durable fence
      even when no values exist.
    - Credential reads, renewals and sign-in exchanges
      snapshot the committed cursor before obtaining material; global registration
      refuses if that owner was erased after the snapshot.
    - A deliberate new sign-in
      takes a new snapshot.
    - Fences survive retention and restarts.
    - Cached globals
      are applied only by ordered reads: an erased value is dropped on each replica's
      next fresh read, without a delayed registration restoring it locally.
    - A global
      registration succeeds only after its rows have been applied and its values are
      available to mask; key destruction that makes a new row unreadable refuses the
      credential.
    - Previously cached retired values retain their existing grace.
    - Bytes
      already handed out, including previously built maskers, cannot be revoked.
    - **SSH exec, SFTP and direct-tcpip were never masked**
      (`sshgateway_channels.go`), so none of them is covered by any of this.

- Six OTHER pieces are now Postgres-backed, so they survive a crash and no longer
  break under a second replica: single-use **attach tickets**, delete-on-read
  **compose results**, and the **lifecycle reaper** (migration 0026 + a
  `pg_try_advisory_lock` around the reap tick, which skips a tick it does not win);
  **run watchers** (migration 0027 — each run's completion watcher is still an
  in-process goroutine blocked on `Runner.Wait`
  ([`internal/api/runs_dispatch.go`](../internal/api/runs_dispatch.go)), but it refreshes a Postgres lease every 30s and
  every replica sweeps for stale leases every 60s, so a run orphaned by a pod that
  never comes back is adopted by one live replica that can serve it, usually within **90–150 s**: a stale lease
  is claimed by the next sweep, and a runner's run only by the replica that holds that runner's session, so it
  waits while no replica holds one — real latency, not instant, and slower than the same-pod
  restart case `ReconcileOnBoot` handles alone); **session recordings** (migration
  0028 — the process default is the Postgres-backed `pg` store, readable from any
  replica; `WARDYN_RECORDING_STORE=fs` still selects the old per-pod directory); and
  the **ground-truth token rotator** ([`cmd/wardynd/gt_rotator.go`](../cmd/wardynd/gt_rotator.go), leader-elected via a
  Postgres advisory lock — a standby takes over within one ~30s backoff).
- Six in-process locks are Postgres advisory locks too ([`internal/db/locks.go`](../internal/db/locks.go)),
  so the work they serialise holds across replicas:
  - the **per-run operation lock**
    (a revive holds it from its claim to its settle, and the lease sweep's
    re-assertion of a kept run's stop and the watcher's reboot mark take it,
    - so a sweep that read a run's lost mark before a revive cannot stop the proxy that
      revive just started, #1480;
    - a sweep never waits for it, it skips a locked run until the next pass),
  - the **site-config** and **capability-enforcement** writers, the **audit chain verify sweep**, and the **AWS SSO** and
    **Azure DevOps sign-in refresh** single-flights, which keep one rotating refresh token from being redeemed twice.
    The AWS SSO one is per stored credential, so one person's sessions renew independently; a capture and the
    credential erase also take the person's AWS SSO lock, and the erase then takes every credential's.
- A seventh, one per take over request, only orders audit rows: a hand back waits up to 5 seconds for a take over
  still writing its rows, on any replica, so `takeover.close` follows `takeover.begin`. If that lock cannot be
  taken, the take over or hand back goes on and a warning is logged.
- They are taken in one order (the take over request's, run operation, run-token mint,
  the person's AWS SSO lock, then each AWS SSO credential's in a fixed order, Azure DevOps sign-in, the gateway audience, the organisation MCP server key, the document locks, the audit sweep, the audit checkpoint signer last), each
  nested lock shares its caller's connection, and none but the take over request's proceeds unlocked.
- A lock
  that cannot be taken answers `503` `lock_unavailable` and is retried.
- A refresh
  that loses its lock (a failover) is cancelled, and its final write is a
  compare-and-set on the stored credential, so it cannot overwrite a newer one.
- A refresh already in flight can still race the new holder at the authority
  across a failover (residual).
- The connection budget is in
  [ENV.md](ENV.md) beside `pool_max_conns`.
- Since 0.8.6 the rest of a run's live state is in Postgres too (migration
  `0129_ha_live_state`), so a request served by any replica sees the same run:
  - **the exec output tail** — the dispatching replica's masker writes each chunk it
    passes to `run_output_chunks` as well as to its memory ring, in batches off the
    runner's path
    - (The bytes are masked before they are inserted.)
    - (The table holds about one tail per run and the final `run_outputs` row's transaction deletes them.)
    - Any replica answers `GET /runs/{id}/output` for a live run from them.
    - If the
      replica that held the tail dies, they are what is left.
    - The run's row is
      written from them as an `incomplete` `capture_gap` when the substrate cannot be
      re-read (what the dead replica's masker still withheld is the gap), audited
      `run.output.finalize` with `from_chunks`.
    - An erased run's chunks are deleted with
      its output and every later write is refused by the same tombstone.
  - **the attach writer slot** — a lease row per run (`run_attach_leases`, six seconds,
    renewed every two).
    - A client is the writer only while its holder id is the row's
      holder; input and resize check it at least once a second and fail closed when
      Postgres does not answer.
    - A take-over served by any replica replaces the lease
      with a reservation for the taker, tells the holder's replica to displace the
      client.
    - And it promotes the taker's own queued client in place, if it has one.
    - No one else's queued client gets the slot.
    - The lease lapses with its replica, and
      `GET /runs/{id}/attach/holder` names a holder on another replica.
    - The attach-mode
      frame a client receives still names only a holder in the same replica.
  - **the window input slot** — a lease row per run (`run_window_leases`, six seconds,
    renewed every two), only with `WARDYN_HA`.
    - Opening a Mac or local window claims it; every replica's browser desktop with control
      of the run ends within 3 seconds, and a replica that cannot read the row for 2 seconds
      ends its own.
  - **run events and kills** — each replica announces its run events and kills over
    `NOTIFY wardyn_live` (one dedicated connection per replica, outside
    `pool_max_conns`).
    - A notice is a hint.
    - The events stream re-reads the run every
      beat, and a kill whose notice is lost still ends the run `KILLED`, because
      dispatch's STARTING to RUNNING compare fails and tears the sandbox down.
  - **the Azure DevOps run token** — `ado_run_pat_state` holds each `minted_pat`
    run's current token sealed under the run owner's `cred` key (AAD: the run id and
    the rendering), the capabilities it was built from and the pause mark.
    - Every mint
      and revoke for a run takes its token lock, so two replicas resolving at once
      create one token, and a pause's revoke cannot interleave with a mint.
    - The count of
      a person's sign-in ends (`ado_signin_ends`) is shared.
    - A person's erasure deletes
      the rows (the `mask_copies` scope) and the manifest fence stops a write after it;
      state that cannot be read or written is a `503`, never a guess.
    - A split migrator
      and app role install grants the app role `SELECT, INSERT, DELETE` on
      `run_output_chunks`, `SELECT, INSERT, UPDATE, DELETE` on `run_attach_leases` and
      `ado_run_pat_state`, and `SELECT, INSERT, UPDATE` on `ado_signin_ends`.
  - **the GitHub installation token hand-back** — `run_github_token_seals` holds each
    `github_token` a run minted, sealed under the run's masking-manifest owner's `cred` key
    (AAD: the run id, the jti and the key version), so a worker on any replica can hand it
    back to GitHub after the run's revoke.
    - A run with no masking manifest keeps no copy.
    - The sealed copy is emptied when its hand-back ends (handed back, expired or
      abandoned); a token no revoke asked for keeps its copy until its row goes.
    - A row goes within one worker pass once it is 5 minutes past the token's expiry, or
      at the person's erasure; the manifest fence stops a write after an erasure.
    - A split migrator and app role install grants the app role
      `SELECT, INSERT, UPDATE, DELETE` on `run_github_token_seals`; without it a GitHub
      token mint fails for a run with a masking manifest, and a revoke shows as
      `broker_error` on `run.revoke`.
- **A desktop Close is shared through the database** (`ui_desktop_closed`): every replica refuses the closed cookie,
  and a stream open on another replica ends within 15 s.
  - While the database is unreachable, open desktops end and new opens are refused until it is back.

### What stays per replica

- These are per-process by design, and under HA they are **per replica**.
- A cap is
  therefore the per-replica cap times the replica count (cap × N):
  - **SSH and UI connection counts**, the **rate limiters** and the auth-failure
    coalescer ([`internal/api/server.go`](../internal/api/server.go)): each replica admits its own cap, so N
    replicas admit up to N times it.
  - **Debounce caches**: the decision-ingest `lastTouch` debounce (`shouldTouch`,
    [`internal/api/internal.go`](../internal/api/internal.go)) and the console's re-assert debounce. N replicas can do
    up to N times the `TouchRun` writes the 30 s debounce was sized for. Load, not
    correctness.
  - **The `/metrics` counters** ([`internal/api/metrics.go`](../internal/api/metrics.go)): a scrape reports one
    replica's slice of the fleet, not the fleet. Sweep gauges come from the shared
    record, so a follower reports the leader's ticks.
  - **The audit spool**, a local append-only file per pod ([`internal/api/auditspool.go`](../internal/api/auditspool.go)),
    the fallback for a failed Postgres write; each replica drains its own back into
    the database.
    - **On `emptyDir` it is lost with the node**: a node failure loses
      whatever that pod had spooled and not yet drained.
    - The chart keeps it on `emptyDir`
      because a persistent volume cannot be shared between replicas.
  - **The image build tracker** (Docker only), and the run-secret sweeper's local cache
    (it drops this replica's own copy of a terminal run's values; the durable rows are
    the leader's pass).
  - **The age identity, when `WARDYN_AGE_KEY` is unset**: each process mints its own
    ephemeral one at boot (`buildSecretStore`, `cmd/wardynd`), so a secret written by
    one replica cannot be decrypted by another. Set the same `WARDYN_AGE_KEY` (or a key
    service) on every replica; the chart refuses an ephemeral key with an external DSN.

### Residual risks

- **SSH exec, SFTP and direct-tcpip were never masked** ([`sshgateway_channels.go`](../internal/api/sshgateway_channels.go)), so
  nothing above covers them. Masking is verbatim only: an encoded or narrated value
  is not caught.
- **Runs that predate 0.8.6 have no masking manifest.** After any restart they are
  refused at the five doors (recording upload, live attach, exec relay, SSH shell,
  live output read) until they end. Runs dispatched by 0.8.6 survive restarts.
- **Masking now depends on Postgres.** With it unreachable, uploads and new attaches
  are refused and live chunks are replaced by the placeholder. That trades
  availability for never persisting a credential.
- **On a Postgres failover, advisory locks can overlap briefly.**
  - Leader actions are
    idempotent and epoch-fenced and the refresh write is a compare-and-set.
  - But a
    refresh already in flight on the old holder can still race the new holder at the
    authority and lose the credential.
  - The person signs in again.
- **An owner's key that does not unwrap fences that owner only.**
  - If a person's
    principal key cannot be unwrapped because its `wrapped_key` is corrupted under the
    local key or Azure Key Vault, a read of the shared registry logs
    `maskstore: the owner's key does not open` at Error, naming the owner and key
    version.
  - Then it handles each of that owner's live values as a destroyed key:
    - Their
      runs are fenced (attach, SSH shell and recording upload answer `503`
      `mask_state_unavailable`) and the rows are tombstoned.
  - Other people's values are
    unaffected and `mask_registry_shared` stays healthy.
  - The remedy is to erase that
    person's credentials through the API; they then store their credentials again and
    their future runs are covered.
  - The fenced runs stay fenced.
  - Only a destroyed generation, or a wrap that
    provably does not open under its own key (the local key, or Key Vault), fences.
  - Every other key failure fails the read instead, so consumers fail closed and
    nothing is fenced or tombstoned:
    - A transient failure (Postgres or the KEK service unreachable): the read fails and
      retries, and consumers fail closed until it succeeds.
    - A key this replica cannot reach (its own `WARDYN_KEY_DOMAINS_FILE` or KEK
      configuration lags, or the key service refuses its access with a 401 or 403):
      - That replica fails its read, and heals once the configuration or the access is
        fixed.
    - A key or mount the service no longer holds (deleted, soft-deleted or renamed), or
      a Key Vault version that is disabled:
      - Every replica fails its read until the key
        is restored or that person's credentials are erased through the API.
    - Under Vault Transit, a wrap that does not open: a version retired by
      `min_decryption_version`, a `WARDYN_VAULT_ADDR` that names another Vault with the
      same mount and key name, or a corrupted `wrapped_key`.
      - A retired version comes back
        when the floor is lowered, and Vault's answer for a corrupted wrap is the one it
        gives another Vault's wrap, so none of these is proof about the row.
      - Every replica
        reading through that Vault fails its read until the floor is lowered and
        `-rewrap-principal-keys` is run, the address is fixed, or that person's
        credentials are erased through the API.
    - Any other answer, including a Vault DR secondary's `472`, a performance
      standby's `473` and an Enterprise `412`: every replica fails its read closed
      until the service answers.
- **A compromised wardynd process still sees every value it masks.** Shredding a
  person's copies is complete only after backups expire or the wrapping key version
  is retired.
- **The elected leader is one replica.** The approval, recording, credential, pause and
  always-egress sweepers run there; if it dies, another takes over within one retry
  interval (about 15 seconds).

## Kubernetes: known gaps

Moved to [kubernetes-known-gaps.md](operations/kubernetes-known-gaps.md#kubernetes-known-gaps).

### Every denial that isn't a 404

Moved to [denials.md](operations/denials.md#every-denial-that-isnt-a-404).
