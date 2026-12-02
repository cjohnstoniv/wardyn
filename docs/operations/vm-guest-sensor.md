# Kernel sensor in a VM guest

## What it is

- Tetragon runs in the guest of a Linux VM sandbox, started by the guest agent before the agent's first process.
- Wardyn's `wardyn-tetragon-ingest`, in its `guest` source, reads Tetragon's JSON export and posts it to the run's own proxy. The proxy sends four fields of each event on to wardynd with the run's token.
- Rows are `kernel.guest_*` audit rows on the run, with `data.stream` set to `ebpf-guest`. They never use a host action name, so a rule written for the host sensor does not match them.
- It is detection, not prevention.

## Turn it on

1. Rebuild the guest image from [`deploy/images/vm-linux`](../../deploy/images/vm-linux/Dockerfile), or add its four `COPY` lines for the sensor to your own.
2. Send `"features": {"guest_kernel_sensor": {"enabled": true}}` in `PUT /site-config`.

The switch is off by default. A run reads it at dispatch. Turn it off to stop new runs from getting a sensor.

## Where it runs

| Run | Result |
|---|---|
| Linux VM on a Docker runner | Yes |
| Kubernetes VM pod | `unsupported` |
| Kata and krun `CC3` | Not offered |
| macOS and Windows VMs | Not offered |

## What it proves

| The in-guest sensor | Proves | Does not prove |
|---|---|---|
| Start row `ready` (`reported_by` `guest_agent`) | The guest agent reported, over a channel outside the guest network and before the agent's first process, that its probe reached Wardyn. On the reference image that report comes from Wardyn's own guest agent | Anything on a custom image beyond what its guest agent chose to say, or anything after the agent gains root in the guest |
| A `kernel.guest_sensor.probe` row | A holder of this run's guest-sensor token sent the start probe bound to that token. The run's proxy matched it, and Wardyn committed it | That a sensor, rather than some other holder of the token, sent it |
| A `kernel.guest_*` event row | It came from a holder of this run's guest-sensor token, through the run's proxy, bound to the run by the proxy's run token | That the agent did not forge it with root in the guest |
| No row for something | Nothing | That it did not happen: drops and a stopped sensor leave no row, and an exec through the dynamic loader is flagged, not prevented |
| A `kernel.guest_sensor.silence` row | The run's proxy, outside the guest, heard nothing from the sensor in time while the run was live and not paused: within `5 min` of the proxy starting (`never_heard`), or `90 s` after it was last heard (`no_heartbeat`) | Why it stopped |

- The silence notice is sent at least once. A notice that Wardyn committed, whose answer was lost on the way back, is sent again, so one silence can leave two `kernel.guest_sensor.silence` rows.
- A paused run is not silent. The proxy asks the run's state at most once a minute while it is paused, writes nothing, and starts the `90 s` clock again when the run is live.

> [!WARNING]
> On the reference image the agent runs as `agent` (uid 1000) with no `sudo`. There it cannot read the token, signal or out-of-memory-kill the sensor, or reach a sensor socket. An image that gives the agent a way to root lets it read the token, stop the sensor and forge rows; treat every row from such a run as agent-controlled.

> [!NOTE]
> Wardyn does not count events Tetragon itself loses in the kernel. The ingest's own drops are in `dropped_total` on `kernel.guest_sensor.ping`.

## Licences

The built image carries Tetragon's licence texts and source link at `/usr/share/doc/wardyn-sensor/tetragon/`. If you publish an image built with the sensor, keep that folder.

## If it says `unsupported`

- `runner_unsupported` means upgrade the runner.
- `proxy_image_unsupported` means the runner's proxy image predates the sensor; move it to this release's image.

## If it says `invalid_guest_response` or `invalid_runner_response`

The start answer held a state or reason outside the fixed list, so Wardyn recorded this fixed reason in place of the text. The guest agent or the runner is not Wardyn's own; rebuild the guest image from this release or upgrade the runner.

## Cost

The memory and boot cost is measured by the `TestLinuxVMGuestSensor/CostLogged` conformance case in the hosted VM job. It boots the guest twice from the same image, once with the sensor and once without, and logs how long each start took and each guest's `MemAvailable` 30 s after its start. The figures come from that job's log. None is listed here until a hosted run has produced them.
