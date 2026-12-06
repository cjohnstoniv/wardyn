# gVisor runtime monitoring

## What it is

- gVisor's runtime monitoring streams trace points from inside a gVisor sandbox to a process outside it. Wardyn uses that stream for Wall (`CC2`) runs, whose agent processes the host kernel sensor cannot see.
- The operator registers a traced runtime, `runsc-trace`, whose static trace session sends points to a Unix socket. `wardyn-tetragon-ingest` listens there (`WARDYN_GVISOR_MONITOR_SOCKET`).
- Points become the existing `kernel.process.exec`, `kernel.network.connect` and `kernel.file.write` rows with `data.stream` set to `gvisor`. They are operator-level rows with no run. Per-run attribution of gVisor events is not qualified in rc.13, and the events stay operator-level until it is.
- It is detection, not prevention. gVisor's own threat model does not trust the Sentry that produces these points, so a rule written for the host sensor (`data.stream` `ebpf`) does not match them.

gVisor is Apache-2.0 (its `LICENSE` file at release `20260601`, the release CI pins). Wardyn reads its documented sink protocol through gVisor's own generated message types; it ships no part of runsc.

## Turn it on (Docker)

1. Write the trace session. The sink must not ignore a setup error, so a container never starts untraced. Every point needs `container_id` in its context fields: Wardyn attributes a point by it. On an arm64 host leave out `open` and `creat`, which arm64 does not have.

   ```json
   {
     "trace_session": {
       "name": "Default",
       "points": [
         {"name": "container/start", "context_fields": ["container_id"]},
         {"name": "sentry/execve", "context_fields": ["container_id", "group_id"]},
         {"name": "syscall/connect/enter", "context_fields": ["container_id", "group_id"]},
         {"name": "syscall/openat/exit", "optional_fields": ["fd_path"], "context_fields": ["container_id", "group_id"]},
         {"name": "syscall/open/exit", "context_fields": ["container_id", "group_id"]},
         {"name": "syscall/creat/exit", "optional_fields": ["fd_path"], "context_fields": ["container_id", "group_id"]}
       ],
       "sinks": [
         {"name": "remote", "config": {"endpoint": "/run/wardyn-gvisor/monitor.sock"}, "ignore_setup_error": false}
       ]
     }
   }
   ```

2. Register the traced runtime beside `runsc`, then restart Docker:

   ```sh
   sudo runsc install --runtime=runsc-trace -- --pod-init-config=/etc/wardyn/gvisor-trace.json
   sudo systemctl restart docker
   ```

   Add any other runsc flags you use (a platform, for example) after `--`. Keep plain `runsc` registered: a host with only `runsc-trace` runs every `CC2` run traced.
3. Run `wardyn-tetragon-ingest` with `WARDYN_GVISOR_MONITOR_SOCKET=/run/wardyn-gvisor/monitor.sock`, the socket's directory mounted from the host. Make that directory `0700`: whoever can connect can write points. The receiver makes the socket `0600`.
4. Send `"features": {"gvisor_monitor": {"enabled": true}}` in `PUT /site-config`.

Upgrade `wardynd` before `wardyn-tetragon-ingest`. A `wardynd` from before this release checks only the `kernel.` prefix: it accepts gVisor rows without this release's checks and reduction, and stores them as the receiver sent them. Later, a `wardynd` that holds the gVisor stream to its actions refuses a whole batch holding one it does not know. The receiver counts a refused batch as dropped and does not send it again, so a newer receiver in front of it loses every row in that batch.

The switch is off by default. A dispatch reads the site configuration once, retrying a failed read once, and that one read decides both the run's ask for monitoring and the dispatch's posture check. A dispatch that cannot read it never reaches sandbox creation (the run fails with `roster_unreadable` at that check), so no run starts unmonitored for want of the read.

## Where it runs

| Run | Result |
|---|---|
| `CC2` container on a Docker host with `runsc-trace` registered | Runs on `runsc-trace` |
| `CC2` container anywhere else | Refused: Kubernetes, a runner older than this release, or a Docker host without `runsc-trace` |
| `CC1`, `CC3` and every VM | Not asked |

Only the run's agent container is traced. The sandboxes of the run's MCP servers are not moved to `runsc-trace`: they start on the `CC2` class's own runtime, `runsc` unless an operator pinned another `runsc` runtime for `CC2`.

The runner selects `runsc-trace` by that exact name, whatever runtime the `CC2` pin names, and refuses the run when it is absent. A refused run fails with `gvisor_monitor_unavailable`. A moved run keeps the ask: it lands on `runsc-trace`, or the move fails with `move_create_failed`, its message naming the cause.

### Kubernetes

Wardyn ships no node installer for this. An operator who wants it configures a containerd runtime handler for runsc with the same `--pod-init-config` on each gVisor node, and runs a receiver on each node. Wardyn's Kubernetes runner does not select that handler in this release, so a run with the switch on is refused there.

On Kubernetes the agent is an ephemeral container in the run's pod, so the `container_id` a point carries is the ephemeral container's, not the pod's.

## What it records

| Row | When |
|---|---|
| `kernel.sensor.bypass` | At dispatch, as before: the host stays blind. `data.gvisor_monitor` is `requested` |
| `kernel.gvisor_monitor.connect` (`coverage` `live`) | The sandbox's sink connection is open, and its container is mapped to the run |
| `kernel.gvisor_monitor.drop` (`coverage` `partial`) | runsc's dropped count for the sink rose (`data.dropped_total`), or the receiver counted points it could not write (`data.unattributed_total`) |
| `kernel.gvisor_monitor.disconnect` (`coverage` `lost`) | The connection closed while Docker still reports the container running, or the receiver stopped or started (below) |
| `kernel.process.exec`, `kernel.network.connect`, `kernel.file.write` | A point from a bound stream. No point is ever written on a run: the row has `data.stream` `gvisor`, no run, `data.correlation` `unmapped`, and the container id the stream named in `data.claimed_container` (never `data.container_id`). It is the stream's claim, not verified. It records the kind, the pid, `data.loader` on an exec and, for a connect, the destination IP and port, and no binary path, arguments, file path or other text the Sentry sent: a run's own masking cannot cover a row with no run, so none of that text is kept. `wardynd` enforces the same limit on any row of the stream it receives: only a coverage row of exactly the receiver's shape keeps its run, every other row is reduced, and one with an action the stream does not write is refused. A reduced row that named a run has `data.reason` `gvisor_unattributed`. A coverage row of a run the control plane no longer has is reduced too: no run, `data.reason` `run_id_not_found`, no `data.coverage` and neither count, and the container in `data.claimed_container`, not `data.container_id` |

- The dropped count is runsc's own. It rides on every message, and `runsc trace list` prints the same counter. Set `WARDYN_GVISOR_RUNSC_ROOT` to the runtime's state root, with `runsc` on the receiver's `PATH`, to poll it every `30 s` as well. The shipped Compose image has no `runsc`, so mount the binary and the state root into the receiver first, or the poll fails and logs a warning every `30 s`.
- A connection belongs to the first container it names, once Docker maps that container to a run. Until then its points are held, and none is a row. A point naming another container or none, a message too long or not decodable, and a point held past the bound are dropped. Each is counted in the heartbeat's `dropped_unmapped` and in the connection's `unattributed_total`, which a `partial` row carries onto the run, so a run that lost points never reads as fully covered.
- A second connection that names a container another open connection holds is refused for good: none of its points is written, and the held run gets a `partial` row. A restart of the container, after its first connection closed, binds normally.
- A container's id comes from the sink's own message. Docker confirms that the container exists and maps to a run, and nothing independent binds the stream to that container. A compromised Sentry can name a sibling's container before the sibling connects. For that reason no point is written as a row of a run: the event rows are operator-level, and a consumer must not read one as evidence about the run its `claimed_container` maps to. The per-run coverage rows (`live`, `partial`, `lost`) carry `data.binding` `claimed`: a stream that named this run's container is open, not proof of which sandbox it is. A `lost` row from the start sweep, which has no stream behind it, says `docker`.
- A connection or receiver that ends before it binds writes no row: no run is known for it. The absence of a `live` row is the signal, and the log names the container.
- A file write is a successful `open` for writing of a sensitive path, the host sensor's list.
- runsc's sink never reconnects. A receiver that stops writes `lost` for each connection it holds. One that starts writes `lost` for each running `runsc-trace` container of a run that started before it listened: that run stays unmonitored until it ends. The start sweep keeps what a failed Docker listing returned and looks again, with backoff, at a container Docker has not yet mapped to a run, up to 20 times (about eight minutes); one still unmapped is named in the log and gets no row.
- When a sink closes and Docker cannot say whether the container is still up (the daemon is down or times out), the receiver retries three times and then writes `lost`: coverage that cannot be asserted is reported as lost. A container Docker reports as gone writes none. A graceful restart can write `lost` twice for one container, once at the stop and once at the next start: treat repeats as one.

| A row | Proves | Does not prove |
|---|---|---|
| `live` | A sink connection is open, its first point named a container Docker maps to the run (`binding` `claimed`), and no other open connection claims it | Which sandbox the stream is, or anything after the agent escapes into the Sentry |
| An event row | A stream that claimed `claimed_container` sent it | That the container is the run's sandbox, or that a compromised Sentry did not forge, misattribute or withhold it |
| No `live` row | The run did not reach the receiver | Why |

## Licences

| Component | Version | Licence |
|---|---|---|
| gVisor (`runsc`, the operator's install) | `20260601` | Apache-2.0 |
| gVisor Go module (`gvisor.dev/gvisor`, the sink's message types) | the `go.mod` pin | Apache-2.0 |
