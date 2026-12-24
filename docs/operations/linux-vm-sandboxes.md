> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Linux VM sandboxes on a runner

- A Linux VM sandbox (`machine_kind: linux_vm` on a run) is a Linux guest under QEMU/KVM, started by a registered `wardyn-runnerd` that offers it.
- It is off by default. The runner's operator turns it on, and the runner offers it only after its start-up probe passes.
- This page is for the operator of a Linux runner host. A run asks for it in New Run, or through the API or the CLI request body.

## What a run gets

| Part | What it is |
|---|---|
| The machine | A versioned q35 machine (for example `pc-q35-10.0`) and a named CPU model, both recorded on the run as `vm_machine` |
| The disk | The run's image converted once to a read-only ext4 base, plus the run's own copy-on-write overlay |
| The boot | Direct kernel boot of the image's own kernel and initrd, with `noresume` |
| The agent | The Wardyn guest agent in the guest starts the harness and serves terminals, as `agent` (uid 1000). It accepts the run's setup once per boot, even after it restarts |
| Shared folders | The folders a container on this runner would get, at the same paths and mode, one unprivileged `virtiofsd` container each. No other host folder is shared, and a guest write lands as the runner's user |
| Guest root in shared folders | Wardyn starts each shared-folder service with rules that forbid guest user and group ID 0. |
| Nested shared folders | A folder whose path is inside another writable folder gets its mount folder made in that folder on the host, as in a container |
| Bound folders | A workspace folder bound to this runner, inside its `--drive-root` ([more](hybrid-laptops.md#a-workspace-folder-on-your-runner)) |
| Drives | An admin or team drive bound to this runner, shared the way a folder is ([Drives](#drives)) |
| Kernel sensor | Off by default. With `features.guest_kernel_sensor` on and a guest image that carries it, Tetragon runs in the guest and its events become `kernel.guest_*` rows ([Kernel sensor in a VM guest](vm-guest-sensor.md)) |
| Synced folders | A folder synced from another computer lands in the guest as in a container: through the guest agent and the image's `sftp-server`, as `agent`. The agent waits for the first sync |
| Confinement | The VM boundary, which the runner treats as the `CC3` family (hardware virtualisation). The run's recorded `confinement_class` stays the one it asked for |
| Network | On a Docker runner, QEMU's only link is the network relay (`wardyn-vmnet`), which hands connections to allowed hosts to the run's proxy. A Kubernetes VM pod has no relay yet |
| Proxy variables | `HTTPS_PROXY`, `HTTP_PROXY` and `WARDYN_PROXY_URL` name the run's proxy. The relay carries a connection to the proxy itself unchanged, and the proxy checks what is sent on it as it checks a container's |
| Open connections | The relay holds at most 1,024 per run on port 80, and 1,024 more on the other granted ports. One past either is refused and reported as `tunnel-limit`; the cap does not evict existing connections; lower process or container resource limits can bind first |
| Refused traffic | A port or host not allowed, a raw IP or an outside DNS resolver: a deny decision each. Dropped IPv6 and ICMP frames: one row a second per kind, with a repeat count. Global IPv6 connects find no route |
| Output | The harness's output is kept on the VM's disk, at most 64 MiB, with a closing line that says so |
| AWS sign-ins | Ending a run wipes `~/.aws/sso/cache` and `~/.aws/cli/cache` in the guest, and the run record says when it cannot |
| Sign-ins | The desktop's keychain and browser profiles are kept in the guest's memory and are gone when the guest shuts down ([Sign-ins in the desktop](#sign-ins-in-the-desktop)) |

- Not in this release: reviving a stopped VM, replacing its proxy, and recovering its output after the VM is gone. Each is refused with a reason.
- A runner whose `--recording-store` is `pg` (the default) or `fs` refuses a Linux VM run with recording on: turn recording off for the run.
- On a remote runner with `--recording-store off`, the gateway records the desktop at Screen and actions while someone watches. A sign-in pause keeps no frames ([Pause the agent to sign in](#pause-the-agent-to-sign-in)).
- A disk size or process limit is not enforced. A policy or governance profile that sets `disk_mib` or `pids_limit` is refused for a Linux VM run. A disk size that is only requested, or filled in as a default, runs and is shown as not enforced.
- Linux VMs need a pool where every runner offers them; a mixed pool refuses them.
- A Windows VM is a desktop-only guest on the same QEMU image, with a second switch and a licence pool ([Windows VM sandboxes](windows-vm-sandboxes.md)).
- **A Linux desktop VM is your own image for now.** The reference guest image has no desktop ([`deploy/images/vm-linux/Dockerfile`](../../deploy/images/vm-linux/Dockerfile)). To get a desktop, build an image that meets the [guest image contract](#the-guest-image-contract) and adds one, and name it with `--image`. Wardyn does not ship an official Linux desktop VM image yet.
- A VM's terminal is a plain shell. Opening it in the agent CLI (`interactive_start: agent`) and watching or taking over the agent's terminal are refused too.

## Requirements

| Requirement | Detail |
|---|---|
| Host | x86-64 Linux with hardware virtualisation and the `kvm` module loaded (`/dev/kvm` exists) |
| Docker engine | A local engine that shares the runner's filesystem. Docker Desktop and a remote `DOCKER_HOST` are refused by the probe |
| `/dev/kvm` access | Its group is not `root`, or it is open to all (mode `0666`). The QEMU container gets that group, never root's |
| Runner user | Any user. A runner that runs as root starts its VM containers as uid 65532 |
| The QEMU image | Built from [`deploy/runner/vm-qemu`](../../deploy/runner/vm-qemu/Dockerfile) and named in `WARDYN_RUNNER_VM_QEMU_IMAGE` |
| The proxy image | Also carries the network relay (`wardyn-vmnet`), so a `proxy_image` pin in `runnerd.json` pins the relay too |

## Turn it on

1. Give `/dev/kvm` a group the runner can hand to its containers. Stock distributions ship it as `root:kvm 0660`, which already works. If it is `root:root`, install a udev rule and reload it:
   ```sh
   echo 'KERNEL=="kvm", GROUP="kvm", MODE="0660", OPTIONS+="static_node=kvm"' | sudo tee /etc/udev/rules.d/99-wardyn-kvm.rules
   sudo udevadm control --reload-rules && sudo udevadm trigger --name-match=kvm
   ```
2. Build the QEMU image on the runner's engine: `docker build -f deploy/runner/vm-qemu/Dockerfile -t wardyn/vm-qemu:local .`
3. Set `WARDYN_RUNNER_LINUX_VM=1` and `WARDYN_RUNNER_VM_QEMU_IMAGE=wardyn/vm-qemu:local` in the runner's environment.
4. Restart the runner. It logs `Linux VM sandboxes are on` with the machine type, CPU model and QEMU version, or `Linux VM sandboxes are off on this runner` with the reason and its fix.

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `WARDYN_RUNNER_LINUX_VM` | (unset, off) | `1` turns Linux VM sandboxes on |
| `WARDYN_RUNNER_VM_QEMU_IMAGE` | (unset) | The QEMU image every VM container starts from |
| `WARDYN_RUNNER_VM_CPU_MODEL` | `Haswell-v4` | The named CPU model every VM gets. QEMU starts it with `enforce`, so a host that lacks a feature refuses instead of giving the guest another CPU |

## The probe's refusals

| Log reason | Fix |
|---|---|
| this host has no /dev/kvm | Turn on virtualisation in the firmware and load `kvm_intel` or `kvm_amd` |
| /dev/kvm belongs to group root | Install the udev rule in step 1 |
| QEMU cannot open /dev/kvm in its container | Fix the group and mode of `/dev/kvm` (step 1), then restart |
| this host's CPU cannot run the VM CPU model | Set `WARDYN_RUNNER_VM_CPU_MODEL` to a model the host supports, for example `Skylake-Client-v4` or `EPYC-v3` |
| the Docker engine does not share this runner's filesystem | Use a local engine |
| no QEMU image | Build the image (step 2) and set `WARDYN_RUNNER_VM_QEMU_IMAGE` |
| cannot share a folder | The QEMU image's `virtiofsd` did not run. VMs stay on, but a VM run that carries a folder is refused. Use an image built from step 2 |

## Drives

- A drive mounts in a VM at the same path and mode as in a container, after the same checks on its folder. Only the person's own folder on the share is served, by its own `virtiofsd` container.
- A read-only drive is read-only three times: in that container's bind, in `virtiofsd --readonly`, and in the guest's mount.

| A Linux VM run asks for | Answer |
|---|---|
| A drive bound to this runner | Mounts |
| The same, on a runner too old to share one, or a Kubernetes runner | Refused at Review: update the runner, or run without drives |
| A person's own Docker or cluster volume, or a drive with no binding | Refused at Review, as in a container on this runner |
| A disk drive kept on a Mac | Refused at Review, naming the Mac |
| A kept work folder | Refused at Review, naming the folder |

- **Who a write lands as.** A guest write lands as the runner's user; a container's lands as the image's agent (uid 1000).
  - If the runner's uid is not 1000, a VM and a container on one drive may fail to change each other's files.
- **Two runs at once.** Two VM runs may use one drive; no rule holds it to one. Do not rely on a file lock across two VMs: in one run on one kernel, a held lock did not stop another VM or the host taking it. Nor on seeing another VM's write at once: its delete took about a second.
- **A size limit.** None is enforced on a drive in a VM, as in a container.
- **A hard link on the host.** One planted inside a person's folder, at a file outside it, reads and writes through to that file, in a VM as in a container.
  - The checks see names, and a hard link has no name to refuse. Keep shell access to the share as tight as the share's contents need.

## Sign-ins in the desktop

- A person may sign in to websites and apps inside a VM's desktop. Those sign-ins enter the sandbox: they are kept, time-limited and audited, not kept out.
- At Init, before any exec, the guest agent mounts an empty tmpfs, the agent user's and mode `0700`, over each path in the table below.
- The guest has no swap, so the tmpfs stays in the guest's memory. It is gone when the guest shuts down: at the run's end, a kill, or a full-spool stop.
- The run's disk, kept for `WARDYN_ENDED_RUN_GRACE` after the run ends, holds none of it. A file the person saves elsewhere is on that disk, where the agent can read it.
- While the run goes on, the agent can use every session the person opened. Closing the desktop tab removes nothing.

| Path under `/home/agent` | What keeps sign-ins there |
|---|---|
| `.local/share/keyrings` | The Secret Service keychain (GNOME Keyring) |
| `.local/share/kwalletd` | KWallet |
| `.mozilla`, `.config/mozilla` | Firefox profiles |
| `.config/chromium`, `.config/google-chrome` | Chromium and Chrome profiles |

| Admin view › Providers › Agents | What a VM desktop running that agent does |
|---|---|
| Sign-ins in a desktop: Allowed (the default) | The paths are writable tmpfs. The run page offers "Pause the agent to sign in" |
| Sign-ins in a desktop: Not allowed | The paths are empty, read-only tmpfs, so the desktop keeps no sign-ins. The pause is refused (`403` `desktop_sign_ins_off`) |

- The setting is read when the run starts. An agent set Not allowed later keeps its running desktops' store, and its pause is refused from then on.
- A run whose runner or guest image predates the store reports none, and the run page says nothing about sign-ins.

### Pause the agent to sign in

1. The person presses "Pause the agent to sign in" on the run page. The guest agent stops the agent's process group (`SIGSTOP`).
2. The desktop keeps running, so the person signs in. This is not the run's freeze, which would stop the desktop too.
3. The person presses "Resume the agent". The guest agent continues the agent's process group (`SIGCONT`).

- Each pause-to-resume writes one `desktop.sign_in.pause` audit row, "paused the agent to sign in inside the desktop". It names who paused and when, never a secret.
- A run that ends while its agent is still paused gets that one row too, on the reconciler's next pass: marked as ended while paused, with the time the run ended. The agent was never resumed.
- The pause is the person's choice. A sign-in made without it is neither paused nor audited.
- On a run whose desktop screen is recorded, the recording keeps no frames while the pause is open. A desktop that connects while it is open, after a restart too, keeps none from its first frame.
- A desktop open on another `wardynd` replica re-reads the pause every second. It stops keeping frames within 2 seconds of the pause, also when a re-read fails or does not answer, and keeps them again once a re-read after the resume answers.

<details>
<summary>Pause fencing: stale stops and continues, and rolling upgrades</summary>

- A recorded desktop that cannot read whether the agent is paused is refused (`503` `desktop_sign_ins_unavailable`).
- A process the agent moved out of its process group (`setsid`) is not stopped.
- If `wardynd` crashes after the guest agent stopped the agent but before the pause was recorded, the agent stays stopped and the run page offers the pause again. Press it, which records the pause (the agent is already stopped), then "Resume the agent".
- A stop that reaches the guest only after a failed pause has continued the agent leaves it stopped the same way, and is recovered the same way.
- A failed pause continues the agent, as a resume does. Once `wardynd` sees that it lost the run's lock meanwhile, it cancels a continue the guest agent has not received yet. Holding the lock again, it stops the agent again if another pause has marked the row since, as a continue already received may have landed after that pause's stop.
- Each pause takes the run's next pause generation, which the database keeps, and so does each stop again. Every stop and continue carries a generation to the guest agent.
- The guest agent drops a request older than the newest it has seen, and a stop that reaches it after the continue of its own generation, and answers `409`. It checks and signals under one lock.
- So a continue that reaches the guest agent late, after a later pause's stop, does not run the agent, and a stop delivered again after the resume does not stop it. The pause-to-resume's audit row says `fenced` true.
- The guest agent keeps that order in `/run`: a restart of its service keeps it, and the guest's boot clears it.
- Once it has seen a generation, the guest agent still obeys a stop with none, as a pause only protects a sign-in, and logs it. It drops a continue with none, answering `409` `stale_unfenced_resume`, and the agent stays paused until a resume with a generation.
- A mixed-version `wardynd` rollout, a `wardynd` rollback, or a `wardyn-runnerd` downgrade mid-run sends requests with none. A resume from the older side then answers `409` and the run stays paused: its failure row's `error` keeps the guest's answer. During a rolling control-plane upgrade, resume from an upgraded `wardynd`, or reboot the VM, which clears `/run`.
- An older side's pause that failed after its stop leaves the agent stopped with no pause recorded, as a `wardynd` crash above does. Press the pause from an upgraded `wardynd`, then resume.
- A run whose `wardyn-runnerd` or guest image predates the pause generation keeps the old order, and its audit row says `fenced` false. Its guest agent signals each request as it handles it, in no set order, and ignores a cancel once a request has reached it.
- On such a run, a continue the guest agent received earlier can still take effect after a later stop, even the stop again. The steps above narrow that gap and do not close it. Upgrade `wardyn-runnerd` and rebuild the guest image to close it.
- On such a run, a `wardynd` that exits, cannot take the lock again within 30 seconds, or fails to stop the agent again leaves such a continue in place. Nothing retries the stop, and the agent runs while the run page says paused.
- A failed stop again answers that the agent could not be paused. Press "Resume the agent", then pause again.

</details>

### Host memory

- QEMU does not lock guest memory (`mem-lock`): the runner starts it unprivileged, with no locked-memory allowance to pin a whole guest.
- So the runner host may page guest memory, the sign-in store with it, to its own swap or hibernation file. On a personal runner that is the developer's own disk.
- To keep guest memory off a host's disk, run VMs on a host with no swap and no hibernation.

## A window on your own computer

- A person can open their own Linux VM run in a native window on the computer its runner is on, with `wardyn window <run>`. It is off by default.
- An admin turns it on with `features.local_window.enabled` in site config. A runner that is already connected picks the change up when it next connects; until then, `wardyn window` says the runner handed out no window nonce.
- The window needs a Linux computer with an X11 display. It has not yet been tried under WSL2.
- Update the runner on that computer and the `wardyn` CLI to 0.11.0 first. An older runner, or one started with `--local-attach=off`, cannot open the window.
- Only the run's creator can open it, on a runner they registered as their own, and not through a delegated token. The runner must be marked `managed_device` by a security admin, or the open is refused with `runner_trust_required` and the person watches the run's browser desktop instead. A window already open stays open if the mark is later removed.
- A background-only run, a run recorded at Screen and actions, a paused run and a run still being prepared are each refused with their reason.
- The window has no clipboard: cut text is dropped both ways.
- While the window is open, the run's browser desktop only watches. A browser desktop with control is closed first, and if it does not close within 5 seconds the window is refused.
- An open window keeps the run from idling. A pause closes it at the next re-check, within 30 seconds, and so does turning the switch off.
- Opening writes `takeover.begin` and closing writes `takeover.close`, both with `surface` `local_window` ([audit actions](../AUDIT-ACTIONS.md)).

| Command | What it does |
|---|---|
| `wardyn window <run>` | On a Linux VM run, opens the run's display in a window on this computer, through the runner's local socket. It prints "The window is open on `<runner>`." and, when the window ends, why |

## On a Kubernetes runner

- A VM on a Kubernetes runner is the run's pod under the `CC3` RuntimeClass, so a microVM runtime such as Kata boots it in a guest kernel of its own.
- Its network, proxy and Secret are a container run's. There is no QEMU image, `/dev/kvm` rule or probe; the node's runtime picks the virtual hardware.

| Setting | Detail |
|---|---|
| `k8s.linuxVM` | Runner chart value, `false` by default. `true` sets `WARDYN_RUNNER_LINUX_VM=1` on the runner |
| `k8s.runtimeClasses.CC3` | The RuntimeClass every VM pod runs under, whatever class the run named. It sets `CC3=<name>` in `WARDYN_CONFINEMENT_MAP`. No name is built in |
| `WARDYN_RUNNER_LINUX_VM` | `1` or unset; any other value stops the runner at boot |

1. Install a RuntimeClass whose handler boots a guest kernel, such as Kata.
2. Upgrade the runner chart with `--set k8s.runtimeClasses.CC3=<name> --set k8s.linuxVM=true`.
3. Restart the runner. It logs `Linux VM sandboxes are on` with the machine type, or `Linux VM sandboxes are off on this runner` with the reason.

- The reason is a missing `CC3` pin or a RuntimeClass that does not exist. The runner then offers no VM, and a `linux_vm` run is refused before anything is created.
- The machine recorded on the run is `runtimeclass:<handler>` in every field, so two runs compare equal only when the same handler started both.
- Drives are refused at Review. The runner's own terminal session recording is refused, as on a Docker runner.

## When the organisation is unreachable

| Situation | Behaviour |
|---|---|
| The link is down when a VM would start | Refused `runner_offline`, as for a container. No VM, intent or run row exists |
| The VM's first lease has lapsed when it would start | Refused "runner create requires a live initial lease", as for a container. Nothing is created |
| The link drops while a VM runs | The VM keeps running with its files. Its proxy keeps enforcing the policy it holds and spools decisions |
| The run token goes unrenewed for 1h5m | The runner stops the VM's proxy. The guest keeps running with no network path |
| A header credential the proxy injects (a stored key, a provider key, a sign-in token) | Asked again from 5 minutes before its lease ends, on a request. If it cannot be read, added up to 15 minutes past the lease and never past the credential's own expiry, then dropped |
| A Git broker token (GitHub App, `git_pat` through the PAT broker, or the GitHub CLI's) | Not added after 30 minutes without a run-token renewal. The proxy retries within about 30 seconds of a refused request; a renewal adds it again. Before that, used until 30 seconds before expiry, at most 1 hour |
| The SSH agent key | The `claude-code` image drops it once the start-up clone ends. An image that never closes the agent holds the key until the proxy stops, at 1h5m offline |
| An MCP credential | Refused from 5 minutes before its lease ends. No grace |
| The VM's audit spool fills (50,000 decisions, or about 29 MiB once the proxy is refused) | The runner asks the guest to power down, keeps the stopped VM and removes the proxy. The runner's log names the run |

- These rules apply only on a runner that offers Linux VM sandboxes. A container run keeps the hold-then-`503` for a full spool.
- The full-spool stop covers Docker-hosted VMs on a person's runner. Kubernetes VMs are not covered.
- Today the console shows a run stopped for a full spool as an exited agent, with no named reason.
- The spool is self-reported by the runner, so it is as trustworthy as the computer. A resident credential stops at its own cap ([hybrid laptops](hybrid-laptops.md#offline-and-revocation)).
- Not in this release: a window that says the organisation is unreachable.

## The guest image contract

- A run's image is an ordinary OCI image. The reference image is [`deploy/images/vm-linux`](../../deploy/images/vm-linux/Dockerfile) (Debian 13, no desktop).
- It is a `linux/amd64` image. The runner checks that from the image's metadata, never by starting it on the host, and refuses an image of another platform.
- It holds exactly one `/boot/vmlinuz-*` and one `/boot/initrd.img-*`, with virtio, ext4 and `qemu_fw_cfg` available. The root filesystem is `/dev/vda`.
- It turns on no swap device, swap file or zram: `/proc/swaps` holds only its header. The guest agent refuses to initialise a guest with any swap on, and the run fails to start.
- Its keychain and browsers keep their data at the sign-in store's paths ([Sign-ins in the desktop](#sign-ins-in-the-desktop)), none of them a symbolic link. The guest agent mounts a tmpfs over each.
- It runs systemd, `qemu-guest-agent` (with `hwclock`, which sets the guest clock), and the Wardyn guest agent at `/usr/local/bin/wardyn-guest-agent` with its unit enabled.
- Rebuild the image, and so its guest agent, with each runner upgrade: an image older than the runner fails to boot, because its guest agent does not answer the runner's session handshake.
- The in-guest kernel sensor under `/usr/local/lib/wardyn-sensor` is optional, and is `0700` root. An image without it records `absent` ([Kernel sensor in a VM guest](vm-guest-sensor.md)).
- It has the user `agent` (uid 1000, home `/home/agent`), as a container agent image does, and `/usr/lib/openssh/sftp-server`, which a folder sync writes through.
- It installs the run's CA from `/sys/firmware/qemu_fw_cfg/by_name/opt/org.wardyn/ca.pem/raw` on every boot, so a VM trusts its own run's CA and never another's.
- Its one NIC is `10.0.2.15/24`, with `10.0.2.2` as gateway and resolver (the network relay's address).

## What the host can see

| On the host | Who can use it |
|---|---|
| `<state>/vm/runs/<run>/ctl/` (QMP, qemu-ga, the guest agent, VNC) | The runner's user only (mode `0700`). VNC has no password, so this directory's mode is its control |
| `<state>/vm/runs/<run>/net/` (the network relay's socket) | The runner's user only |
| `<state>/vm/images/v2/<image id>/` (the converted base; one an earlier release left directly under `images/` is never read by a new run, and can be deleted once no run that release started remains) | The runner's user only; shared read-only by every run of that image |

- QEMU listens on no TCP port. Its serial console goes to the QEMU container's log.
- fw_cfg carries the run id and the run's CA certificates, never a key or a secret.

## The run record

- Migration `0217_run_machine_kind` adds `agent_runs.machine_kind` (empty for every container run, as before) and `agent_runs.vm_machine`.
- A Linux VM run whose runner does not say which machine it started is stopped and fails; it never runs unrecorded.
