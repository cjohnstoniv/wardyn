# Register a runner

A runner holds its own Ed25519 key. Registration creates an **unclaimed** runner: it cannot receive a run or relay traffic until its owner confirms the fingerprint. The organisation must configure `WARDYN_RUNNER_ORG_URL` with its public HTTPS URL; HTTP is accepted only for loopback development.

From 0.9 the control plane places runs on a claimed runner through its owner's user pools ([Runner pools](operations/runner-pools.md)). The quickest path is [Set up a runner](#set-up-a-runner); the steps below are the same flow by hand.

## Requirements

| Requirement | Detail |
|---|---|
| Docker | A reachable engine for the person. `serve` exits at startup, with the reason, when it is not: a runner never shows Online and then refuses runs. |
| Native Linux Docker | Works with the defaults: the relay listens on the default bridge's gateway, and a run's proxy reaches it through Docker's host-gateway. |
| Docker Desktop (Windows through WSL2) | Works, and needs no relay flag: `setup` finds `127.0.0.1` and checks it. Verified. |
| Docker Desktop (macOS) | Needs no relay flag. Expected, not yet verified. |
| Rancher Desktop, dockerd (moby) engine, on macOS and on Windows through WSL2 | Expected, not yet verified. On macOS the proxy reaches a loopback relay at `192.168.5.2`; on WSL2 the relay listens on Rancher Desktop's `veth-rd-wsl` address (`192.168.143.2`). The startup check proves it on each computer. |
| Other VM-backed engines (Colima, Podman machine, OrbStack, rootless Docker) | Work when the startup reachability check passes; not verified by us. `--relay-host-target` is the knob when it does not. |
| Podman on Linux (docker-compat API) | Unsupported and not verified in 0.9.1: the startup check is expected to refuse it. |
| Rancher Desktop, containerd (nerdctl) mode | Unsupported: it has no Docker API. Switch Rancher Desktop to the dockerd (moby) engine. |
| `DOCKER_HOST` | `runnerd` follows `DOCKER_HOST`, else a selected docker context that is a local unix socket; a tcp, ssh or TLS context is refused. Point `DOCKER_HOST` at the engine's socket, for example `unix://$HOME/.rd/docker.sock` for Rancher Desktop (expected) or `unix://$HOME/.colima/default/docker.sock` for Colima (expected). |
| An explicit relay flag | `--relay-listen` accepts loopback on any engine, the native bridge gateway, or the `veth-rd-wsl` address. It never accepts `0.0.0.0` or another interface's address. The startup check still has to pass. |
| A relay source list | `WARDYN_RELAY_ALLOWED_SOURCES`, off by default. Native Linux Docker: list the subnets a run's proxy dials from (`docker network inspect`); with no list, `serve` warns once at start that any container on the computer can connect. VM-backed engines: proxies arrive from loopback or the VM's forwarder, so a list either refuses every proxy or admits every local process. |
| The relay's port | The port of the org's `WARDYN_CONTROL_PLANE_URL` (`8443` by default), not the org URL's. No control plane may listen on that loopback port on the same computer. |
| A privileged port | For a runner installed as a user service, the control-plane URL's port must be 1024 or higher. A user service cannot bind a port such as `:443`, so it cannot be relayed; this fails at the first run, not at the startup check. |
| Internal network | `serve` creates the `--internal-network` bridge (default `wardyn-internal`) when it is missing. |
| Architecture | The runner reports its engine's (`amd64` or `arm64`). Images are multi-arch indexes, or the organisation names an `@arm64` entry in `WARDYN_AGENT_IMAGES` and `WARDYN_PROXY_IMAGE_ARM64`; see [Multi-arch images](adoption/corp-image-authoring.md#multi-arch-images). |
| Windows | There is no native binary: run the runner inside WSL2 with Docker Desktop's WSL integration. |
| Permission | `POST /api/v1/me/runners/tokens` needs the [`self_host_runner`](operations/capabilities.md#self_host_runner) permission (`403` `capability_feature`, target `me.runners.tokens`: "Hosting your own runner isn't available to you. Ask your admin for the self_host_runner permission."). Admins are never asked. |

- A Docker engine, or a relay address no proxy can reach, that fails the startup check is an error; systemd `Restart=on-failure` and launchd `KeepAlive` retry it.
- On macOS verify a download with `shasum -a 256 <file>`; on Linux, `sha256sum <file>`.
- On Docker Desktop, or any VM-backed Docker, pass `--total-disk <GB>` to `register` (free disk measures 0 there).

### The startup reachability check

`serve` and `setup` prove the relay address before they use it: on this engine, a throwaway container from the proxy image, on the `--internal-network` bridge, must connect to the relay's address (up to three tries per address pair, 0, 2 and 4 s apart). `setup` runs it before it spends the token when it already knows an image the engine has; otherwise (a development build without `--proxy-image`, or a release image this engine cannot pull) it runs after registering, with the image the organisation names. `serve` runs it before it shows Online.

| If the check | Then |
|---|---|
| Passes | `setup` prints the listen address and the target a proxy reaches it at, and pins both in the service settings (`WARDYN_RELAY_LISTEN` and `WARDYN_RELAY_HOST_TARGET`, even when the target is `host-gateway`) on a VM-backed engine. `serve` checks that one pair. |
| Fails | It exits with the engine's name, each address pair it tried and why it failed. Before registering, `setup` adds that no token was spent; after, that no new token is needed. The service is not installed. |

- `--relay-listen` / `WARDYN_RELAY_LISTEN` fixes where the relay listens, and `--relay-host-target` / `WARDYN_RELAY_HOST_TARGET` fixes the address a proxy dials: `host-gateway` or an IP address. A value you give is checked as given and never replaced by a guess.
- On a native engine with a firewall that drops container-to-host traffic (`firewalld`, `ufw`), the check fails; allow the bridge to reach the relay port.
- When `DOCKER_HOST` names an engine other than this computer's own dockerd (Rancher Desktop on WSL2 beside a distro-local dockerd), pass both flags: `--relay-listen 192.168.143.2 --relay-host-target 192.168.143.2`.
- The check pulls the proxy image first. A registry that needs a login: run `docker pull` on the image as yourself, and the runner uses the local copy.

## Register and claim by hand

1. Sign in under your personal account and run `wardyn runner token`. The token is printed once to stdout and expires after one hour. Save it in a private file for the runner.
2. On the runner host, run `wardyn-runnerd register --org https://wardyn.example.com --token-file ./registration-token --name my-laptop`. The runner generates its key locally and prints its fingerprint, what it measured and the limits it sent (see [Runner limits](#runner-limits)).
3. Under that same owner's personal account, run `wardyn runner claim --url https://wardyn.example.com --pool NAME --default`. The CLI reads the local runner identity and confirms its fingerprint. An administrator's personal account can claim its own runner; administrator credentials cannot claim for another person.

The claim runs with the person's own API token in `WARDYN_TOKEN`, or in *Settings → My runner* by pasting the fingerprint the runner printed. `--pool` puts the runner in your own pool of that name, made if you have none, and `--default` makes it your default; the console claim dialog has the same pool field and "Make it my default pool" box. A claimed runner in none of your pools runs nothing (`placement_unavailable`).

A refused claim is `403` `runner_claim_mismatch`. Once the owner matched, its message names the cause:

| Cause | Do |
|---|---|
| A different organisation URL than the control plane's now | Register again |
| The runner was revoked | Register again |
| Already claimed | Nothing; it is yours |
| The registration expired before the claim | Mint a new token and register again |
| The fingerprint does not match | Compare it with what the runner printed |

Another person's runner and an unknown id get one generic message, so a refusal never says whose runner it is.

An operator can mint for a named person with `wardyn runner token --owner <principal>`, with no `self_host_runner` grant needed. An email resolves to the person's principal; an unknown or ambiguous owner is refused `422` `runner_owner_invalid`. That token expires after 72 hours and still requires the named owner's fingerprint claim. Every token is single-use, including self-minted tokens. An unclaimed runner expires after 24 hours.

The default state directory is `wardyn/runner` beneath the operating system's user configuration directory. Pass the same `--state-dir` to registration, serving and claim when overriding it. The key and identity metadata are regular files with mode `0600` in a private directory. Loading refuses an unsafe key file, a changed fingerprint or a different organisation URL.

Registration never overwrites an existing identity. If registration fails after key creation, use a new private state directory. The error carries the server's reason; obtain a fresh token only when the server refused the token or had already used it. A revoked runner must register a new key and complete a new owner claim; reusing its old key does not reactivate it. A security admin revokes a runner with `DELETE /api/v1/runners/{id}`; its owner can revoke their own with `DELETE /api/v1/me/runners/{id}`, adding `?reason=not_mine` for a runner someone else registered with a token made for them. Revocation ends every run on the runner KILLED in the same transaction, then closes its live session on the replica that served the request, and within one 15-second ping interval on another replica; revoking a runner whose session already dropped succeeds (`200`, state `revoked`); migration `0151_runner_revoked_by` records who revoked it and why. Delete the single-use token file after registration.

The API doors are `POST /api/v1/me/runners/tokens`, operator-only `POST /api/v1/runners/tokens`, anonymous token redemption at `POST /api/v1/runners/register`, and owner-only `POST /api/v1/me/runners/{id}/claim`. Registration responses carry a runner id, fingerprint, state and organisation binding, never a human identity. Inventory and revocation use the separate runners management surface.

Migration `0142_runner_registration` adds hashed single-use registration tokens and organisation URL bindings to the existing runners table. It does not change run placement records.

Migration `0152_runner_pools` adds the runner pool catalogue: pools, their members, the use policies of organization pools and the organization defaults. It records no run binding, and a pool never claims or transfers a runner. Migration `0158_runner_pool_limits` adds the pool's `limits`: `limits` on create sets them and `limits` on update replaces the whole block (an omitted field, such as `max_concurrent_runs`, is removed and is then set by the pool's runners). [Runner pools](operations/runner-pools.md) says what a pool is and how its limits, barriers and queue apply to a run.

## Runner enablement

| Stored configuration | Admission |
|---|---|
| `runners` absent or `runners.enabled` false | Refused before registration, mint, or claim effects. |
| Site configuration unreadable | Refused; retry after configuration recovers. |
| `runners.enabled` true | Identity and route authorization checks still apply. |
| Generic `PUT /site-config` | Retains stored runner settings; cannot enable or disable runners. |

An administrator turns runners on at **Admin → Runners**, or with `PUT /api/v1/runners/settings {"enabled": true}`; only a super admin can, and each change is audited as `runners.enabled.set`. The same route takes `{"require_managed_device": true}`, which refuses a new local run on a `personal`-trust runner (`runner_trust_required`); it is off by default and a field left out is left as stored ([Device posture](operations/hybrid-laptops.md#device-posture)). It takes `{"machine_kind_denials": [{"trust_class": "personal", "machine_kind": "linux_vm"}]}`, the whole deny list (`[]` clears it); an entry with a `site_id`, a live [site](operations/sites.md), holds only there. It also takes `mdm_device_ca_pem` and `mdm_device_crl_url`, set both or clear both (an empty string clears), and `mdm_device_crl_urls`, further CRL URLs for a bundle with more than one issuing CA (`[]` clears it), `mdm_device_cert_match` and `mdm_device_cert_required`, which make a macOS sandbox need the Mac's MDM device certificate ([MDM device certificate](operations/macos-vms.md#mdm-device-certificate)); each is audited as `runners.mdm_device.set`. Setting a CA where none was set, or clearing it, makes each replica's periodic recheck end each connected Mac runner's session once, and the runner reconnects ([what happens to connected Macs](operations/macos-vms.md#mdm-device-certificate)). Nothing ends a session at the moment of the change. The separate `enabled` switch below acts differently. Turning on is refused until `WARDYN_RUNNER_ORG_URL` is HTTPS (`http` is accepted only for localhost) and `WARDYN_CONTROL_PLANE_URL` is HTTPS with no localhost exception, because the relay serves only on the internal TLS listener. Turning off is never refused. Off stops new registrations, claims and stream connections and ends at once every live runner session the replica that served the request holds. A session another replica holds is ended by that replica's periodic recheck, and until then every sandbox create on a runner re-reads the switch first, so it gets no new work. `PUT /site-config` names `runners` only to echo the stored value: a different one, an MDM CA or CRL URL included, is refused with `site_config_runners_via_own_route`.

## Runner inventory and unused tokens

| Route | Who | Answers |
|---|---|---|
| `GET /api/v1/runners?state=active\|revoked\|all&limit=&offset=` | admin or `security_admin` | Every person's runners, owner named; default `active` (unclaimed and claimed). `online` is the live session, and `usage` is what its runs hold now. |
| `GET /api/v1/runners/{id}` | admin or `security_admin` | One runner, revoked included. |
| `GET /api/v1/me/runners`, `GET /api/v1/me/runners/{id}` | the owner | The caller's own runners only; another person's runner and an absent id answer alike. An unclaimed runner's fingerprint is abbreviated here, so it cannot be copied from the console into the claim. |
| `GET /api/v1/runners/tokens?owner=&limit=&offset=` | admin or `security_admin` | Unused, unexpired registration tokens, optionally one person's. No token value is ever returned. |
| `DELETE /api/v1/runners/tokens/{id}` | admin or `security_admin` | The token stops being redeemable at once; audited as `runner.token.revoke`. Minting stays admin only. |
| `GET /api/v1/runners/settings` | admin or `security_admin` | `{"enabled": bool, "require_managed_device": bool, "machine_kind_denials": []}`, all always present (`false` and `[]` included), plus `mdm_device_ca_pem`, `mdm_device_crl_url`, `mdm_device_crl_urls`, `mdm_device_cert_required` and `mdm_device_cert_match` when set; readable while the runner routes refuse. |
| `PUT /api/v1/me/runners/{id}` | the owner | `{"limits": {...}}` declares the runner's limits; see [Runner limits](#runner-limits). |
| `GET /api/v1/me/runners/{id}/folders?path=&survey=1` | the owner | A folder-only runner's folders under `path` (its roots when empty): names, file counts and sizes; `survey=1` adds what a run would get. See [hybrid-laptops.md](operations/hybrid-laptops.md#a-folder-on-your-computer-for-a-remote-sandbox). |
| `GET /api/v1/me/runner-pools` | any signed-in person | The pools you may use (for an admin, without the oversight rows); accepts `run_type`. |

Both lists are paged (200 rows by default, `limit` up to 1000 and `offset`) and set `X-Wardyn-Truncated` when more exist; the SDK's `ListMyRunners` reads every page. An unclaimed runner older than 24 hours is not listed, and the periodic sweep deletes it, freeing its key to register again. On a person's own list `minted_by_email` names the minter when someone else minted the token and an email is held. A runner another person revoked stays on its owner's list for seven days, with `revoked_by_email`; the owner's own revoke and older ones are hidden. Every view carries `machine_name`, the host name the runner reported at registration and again on each connect, the latest kept. It is runner-reported, never verified and never an identity; a name over 253 bytes or with a control character is refused at registration and not stored from a connect. `wardyn runner list` shows it as MACHINE. A view also carries `arch` (`amd64` or `arm64`), the CPU architecture of the runner's Docker engine, reported the same way and omitted until the runner reports one or when its engine could not be asked; `wardyn runner list` shows it as ARCH, and a value other than those two is refused at registration. A claimed runner's view carries `capacity`, `classes` and `allowed_roots` from its last `caps` event, and omits them until it has connected to the replica that answers. A Mac runner's view carries `macos_vm` the same way: the `macos_vm` object of that event (its allowance, base image state, harnesses, desktop and sign-ins) as the runner sent it, absent when the runner offers no macOS VM. The mint answers (`POST /api/v1/runners/tokens`, `POST /api/v1/me/runners/tokens`) carry `org_url`, the URL `wardyn-runnerd register --org` must match, and `proxy_image`, the control plane's `WARDYN_PROXY_IMAGE` (omitted when unset), which a runner set up from that token should use; a token list never carries either. The runner views report what a runner said about itself as reported, never as verified.

`wardyn runner list` (shows ID, MACHINE, ARCH, LAST SEEN and FINGERPRINT beside name, kind, state and runs; `--all` for every person's runners; `--no-limits` for those with none declared; `--limit` and `--offset` page the list), `wardyn runner revoke <runner>` (your own runner, by id or name) and `wardyn runner tokens list [--owner]|revoke` use these routes.

For an organization's runner a security operator runs `wardyn runner org-token mint --name <label>`, `wardyn runner claim-org <id> --fingerprint <fp>` and `wardyn runner trust <id> <class> --reason <why>`.

## Runner limits

Every runner declares its limits: Runs at once (`runs_at_once`, 1 to 64 for a self-hosted runner), a total all its runs at once may use (`total`) and what one run may use (`per_run`), each in CPU (`cpu_millis`, at least one CPU), memory (`memory_mib`) and disk (`disk_mib`, whole GiB). No per-run amount is past its total. A runner with none declared takes no run: a launch that could only go there is refused `runner_limits_unset`. Migration `0174_runner_limits` gives a runner registered before it none, so its owner sets them.

`wardyn-runnerd register` measures the computer: the CPUs and memory Docker reports, and the free disk of Docker's data root when the engine is local (not Docker Desktop). It proposes half of each as the total, and per run the total divided by Runs at once, at least 1 CPU and 1 GB. Runs at once defaults to half the CPUs. `--max-runs`, `--total-cpu`, `--total-memory`, `--total-disk`, `--per-run-cpu`, `--per-run-memory` and `--per-run-disk` (CPUs and GB) override any of it. A total past what the computer reports is refused, and a disk it cannot measure must be given, before the token is spent. At a terminal, `register` asks for each limit not given as a flag and offers the proposal, which Enter accepts; when its input or its output is not a terminal it asks nothing and registers with the proposal. The server refuses a registration without limits (`runner_limits_required`).

| Who | Can |
|---|---|
| The owner | Change them with `wardyn runner set <runner> [--max-runs N] [--total-cpu N --total-memory GB --total-disk GB] [--per-run-cpu N --per-run-memory GB --per-run-disk GB]` or `PUT /api/v1/me/runners/{id}` with the whole `limits` set; audited as `runner.update` with the set before and after. A total past the CPUs or memory the runner last reported is refused. |
| An administrator | Read them on `/runners`. No route changes another person's runner, since the machine is theirs. A security operator sets an organization's runner's limits with `PUT /api/v1/runners/{id}`, also audited as `runner.update`. |

- Every runner view carries `kind`, `limits` (`null` until set) and `usage`. `usage.in_use` counts the runs holding a sandbox on the runner and adds up what they reserve: the CPU and memory each was given and its main drive. `usage.in_use.macos_vm_runs` is how many of those runs are macOS VMs, absent for none. `usage.available` is the total less that, and nothing while the runner is offline. `usage.reported` is what the runner last said it has; `usage.disk_capped` is false where its disk limits are counted, not enforced.
- Placement offers a run only to a runner whose per-run limit holds the run's size, and holds every run to the runner's Runs at once and totals. A create, a queue promotion, a queued run's start and a revive that starts an agent each count under the runner's row lock.
- A run whose runners all lack room waits in its pool's queue, with reason `runner_pool_runners_at_capacity`, whatever the pool's own cap.
- Lowering a limit ends no run. Any change lets waiting runs be looked at again at once.
- Each sandbox create carries Runs at once, and the runner refuses one past the runs it still holds itself. This backstop only catches a count the control plane got wrong.

Migration `0144_runner_minted_by` records on each runner who minted the registration token it redeemed, so the owner's list can tell a token they made from one an administrator made for them.

## Runner labels

A runner carries two sets of labels, each at most 16, in Kubernetes label syntax.

- **Proposed** (`asserted_labels`): what the runner sent at registration, with `wardyn-runnerd register --label key=value` (repeat it) or the chart's `labels` value. It is the runner's own claim, shown and never trusted.
- **Confirmed** (`labels`): what a security operator wrote, with `wardyn runner label <runner-id> [key=value ...]` or `PUT /api/v1/runners/{id}/labels`. It replaces the whole set, `{}` or no arguments clears it, and it needs a claimed runner. `--accept-proposed` starts from the proposed set. Each change is audited as `runner.label.write`.

Only confirmed labels reach audit: `run.create` and `run.queue.start` record the run's runner's as `runner_labels`, the run read shows the runner's current ones, and the OpenTelemetry export carries them as `wardyn.runner_label.<key>`. A label change never touches a running run. The recommended keys are `cluster` and `region`; any other key works the same way.

A runner proposing labels registers only against a control plane that runs this release: an older one refuses the request.

## Runner and organisation versions

- The runner and the organisation speak one wire protocol version, and a session is refused outright when they differ. No release so far has changed it, so a release does not by itself end a session.
- A newer feature is negotiated: the runner states what it serves in its `caps` event, and the organisation sends it only what the runner said. An older runner therefore keeps working with fewer features; for example it keeps every run's output, because `caps.retire` is absent and the organisation queues no `retire_run` for it.
- A runner says it binds a workspace folder bound to it (`caps.bound_folders`, from 0.10.0-rc.9). An older runner says nothing, and the organisation refuses it a run with such a folder (`placement_local_path`) until it is updated.
- A Mac runner says whether it can delete a kept machine only if its own record says the machine expired (`caps.macos_vm.kept_conditional_delete`, from 0.10.2). An older runner says nothing, and the organisation sends it no expiry delete: it removes any machine it is told to. The Mac's own sweep removes an expired machine instead.
- A runner also says whether its substrate keeps an ended sandbox (`caps.ends_unkept`, from 0.9.4): a pool with a Kubernetes runner in it offers no `main_drive.keep`. An older runner says nothing and is read as one that keeps.
- The organisation ignores a field in `caps` it does not know, but it refuses an event kind it does not know. A runner newer than its organisation can therefore be refused when it sends a kind the organisation lacks, and a new runner's proxy settings may not suit an older proxy image. Upgrade the organisation first, then its runners.
- A runner's proxy writes a spool record at version 3 (`policy_version`, the TLS groups on an egress row) only once the organisation's last connect said it stores version 3; the runner names that version in its accept (`org_record_version`), and a runner that names none is read as unknown, so a proxy writes no such field to it. Below version 3 the rows go without those fields, so an older organisation's replay is not held by newly written rows. The local spool a runner from before runners sent decisions to the organisation still writes never carries version 3, so its rows have neither. A row already spooled at version 3, or sent unacknowledged by an earlier session, stays: the replay holds before it and carries on in order once the organisation stores version 3 again. Upgrade the organisation first, then its runners. Before rolling wardynd back below 0.11.0-rc.13, end every runner-hosted run and keep its runner connected until the run's exit has reached the organisation; a runner sends a run's exit only after the run's whole backlog. A run still live when wardynd stops keeps writing version-3 rows, and its runner holds them, and the run's exit, until wardynd is upgraded again. Confirm the drain run by run: let each run end on its own and look for its `run.complete` row, which carries the exit's `exit_code` and `generation` (a failed run writes one too); for a run an operator already stopped there is no such row, so someone with database access looks for its `runner_execution_exits` row by `run_id` and `generation`. The runner's log warning `holding a run's audit replay` shows only a run held for a record the organisation cannot yet store, so a quiet log confirms nothing. A drain you cannot confirm this way is unconfirmed: put off the rollback, because it may lose the held rows, which stay on a runner's disk and never reach the organisation if it does not reconnect.
- After a runner is downgraded to a release without `caps.retire`, a `retire_run` that was already deferred for it stays idle until the runner is upgraded again. The run's output and spool are kept meanwhile.

## Serving

`wardyn-runnerd setup` starts `serve` for you. To run it by hand, use the prebuilt `wardyn-runnerd-<os>-<arch>` from the release (a source build needs the `docker` tag), then connect the registered identity:

```sh
wardyn-runnerd serve --org https://wardyn.example \
  --internal-network wardyn-internal
```

Leave `--proxy-image` out and the runner follows the proxy image the organisation names at every connect. Giving it, as the console's command does where the organisation keeps one proxy image, pins that image: the runner never follows the organisation again, and logs a warning when the organisation names a different release. The relay flags are needed only when the [startup check](#the-startup-reachability-check) refuses.

| Setting | Behaviour |
|---|---|
| `--state-dir` | Uses the registration directory; defaults to the user's private runner configuration directory. |
| `--proxy-image` / `WARDYN_PROXY_IMAGE` | The flag, then the variable, then the image the register answer named for this runner's architecture (kept in `runner.json`), then, on a release binary, `ghcr.io/cjohnstoniv/wardyn-proxy:<version>`. A development build with none of these must pass it. |
| `--relay-listen` / `WARDYN_RELAY_LISTEN` | Where the run relay listens, instead of the engine's default; any engine, loopback included. See [the startup check](#the-startup-reachability-check). |
| `--relay-host-target` / `WARDYN_RELAY_HOST_TARGET` | The address a run's proxy dials to reach the relay: `host-gateway` or an IP address. `setup` pins the one it proved on a VM-backed engine. |
| `--trusted-ca-file` / `WARDYN_TRUSTED_CA_FILE` | Extra roots for every run's proxy and sandbox, 64 KiB at most; `SSL_CERT_FILE` and `SSL_CERT_DIR` are not read. On a Kubernetes runner it and the organisation's bundle share one 128 KiB environment variable, and a run whose pair is bigger is refused at create. See [A corporate CA on a laptop runner](operations/hybrid-laptops.md#a-corporate-ca-on-a-laptop-runner). |
| `--org-ca-file` / `WARDYN_ORG_CA_FILE` | Extra roots for the runner's own connection to the organisation, registration included, and for nothing else: no run's proxy or sandbox gets them. Not writable by group or others; owned by you or root. With `--trusted-ca-file` too, the organisation connection trusts both. |
| `--internal-network` / `WARDYN_INTERNAL_NETWORK` | Local Docker bridge for proxy sidecars; defaults to `wardyn-internal` and is created when missing. |
| `--recording-store` / `WARDYN_RECORDING_STORE` | Organisation recording mode: `pg` or `fs` enables capture; `off` disables capture. Default `pg`; no local database is created. |
| `--local-attach` | `on` (default) lets a person's `wardyn` CLI on this computer attach to this runner's runs over a per-user socket, only while the organisation turns local attach on and only for a ticket the organisation minted; `off` never opens the socket or advertises it. The host's own Docker can already open these sandboxes. |

Identity and organisation binding are checked before connecting. Private lifecycle and output state survive reconnects. After a restart, a Docker runner keeps each run's proxy until the lapse time it saved from that run's last lease, never more than 65 minutes after the restart, and the organisation's fresh lease on reconnect continues the run. A run past that time, one whose creation did not finish, one whose last change failed or whose last start or command lost its result, and one already being contained are contained before new work is admitted, and stop reaching the network until each is revived. The first revive of such a run queues its recovery on the runner and asks you to revive it again once the runner has reconnected ([offline runner recovery](runner-offline.md)). Revocation stops reconnects while local containment continues until the daemon exits.

## Install the CLI

Install the CLI with the line under *Get the CLI* in the console. Managed Macs: the `.pkg`. Scripts and air-gapped hosts: the release files and [VERIFY.md](VERIFY.md#5-verify-the-release-assets).

| Rank | Path | For | What checks it |
|---|---|---|---|
| 1 | `install-cli.sh` (macOS, Linux, WSL2) or `install-cli.ps1` (Windows), release assets | every person | A checksum from the same place, which catches a broken download and not a tampered release, and cosign when it is on `PATH`. [What it checks](VERIFY.md#what-install-cli-checks) |
| 2 | `wardyn-runnerd.pkg` | managed Macs (MDM) | You: current release packages are signed and notarized; some earlier ones and a build without the signing secrets are unsigned. Check the hash against the signed `SHA256SUMS` ([VERIFY.md](VERIFY.md#5-verify-the-release-assets)) |
| 3 | The raw `wardyn-<os>-<arch>` with `SHA256SUMS` (and `.sig`, `.pem`) | CI and air-gapped hosts | You, by [VERIFY.md](VERIFY.md#5-verify-the-release-assets) |

```sh
curl -fsSL https://github.com/cjohnstoniv/wardyn/releases/download/v<version>/install-cli.sh | sh
# Windows (PowerShell): irm https://github.com/cjohnstoniv/wardyn/releases/download/v<version>/install-cli.ps1 | iex
```

| Option | What it does |
|---|---|
| `--version <x.y.z>` | Installs that release instead of the script's own |
| `--artifact-base <url>` or `WARDYN_ARTIFACT_BASE` | Fetches `<url>/v<version>/<asset>` from an internal mirror holding the release's asset names; `https://` only, and the flag wins over the variable. `irm \| iex` cannot pass an argument, so PowerShell reads the variable |
| `--ca-file <pem>` | Trusts that CA file for these downloads only (curl `--cacert`, which replaces curl's default roots for them); not kept. PowerShell uses the Windows certificate store |
| `--require-signature` | Refuses unless cosign verified `SHA256SUMS` |
| `--org <url>` | Prints the exact `wardyn login <url>` line at the end |

- The script installs only `wardyn`, for you and without sudo, into the first writable directory of `/usr/local/bin`, `~/.local/bin` and `~/bin` (Windows: `%LOCALAPPDATA%\Wardyn\bin`, added to your user `PATH`). It refuses root.
- It writes a sibling file and renames it over the old one, so re-running it upgrades.
- On Windows a running `wardyn.exe` cannot be replaced, so the script renames it to `wardyn.exe.old`, moves the new one in, then deletes the `.old` file. If the move fails or is interrupted, the script renames `wardyn.exe.old` back and reports the error. If the computer stopped mid-swap, the next run of the script puts `wardyn.exe.old` back before it downloads anything.
- It never signs in and never writes a token or `cli.json`; it ends with `wardyn login <your organisation's URL>`.
- The release asset `install.sh` is the platform installer, not this script. The runner wrapper ships only inside `wardyn-runner-units.tar.gz`, as `runner/install.sh`.
- An operator whose computers cannot reach GitHub sets `WARDYN_CLI_ARTIFACT_BASE` on the server ([ENV.md](ENV.md#wardyn_cli_artifact_base)). The console's install line then uses that mirror, and `/healthz` shows its host name to anyone who reaches the console.

## Set up a runner

`wardyn-runnerd setup` is the one command: it registers this computer, creates the proxy bridge, installs the binary and a per-user service, and starts it. It is idempotent, so running it again is safe: an existing identity is never registered again, and the service files are rewritten and restarted. On a Mac, setup waits up to 10 seconds for the running LaunchAgent to stop before it starts the new one. If it still cannot start it, it says so and prints the `launchctl bootstrap` command that starts it.

The service is per user, not a root service: the runner identity sits in the person's own configuration directory, where `wardyn runner claim` looks for it. A managed fleet installs the macOS `.pkg` for the whole computer ([Installing with a macOS package and MDM](operations/hybrid-laptops.md#installing-with-a-macos-package-and-mdm)), where each person registers with `wardyn-runnerd register` instead of `setup`.

Nothing here needs a compiler: every release publishes prebuilt `wardyn-runnerd` and `wardyn` binaries for macOS (Apple silicon and Intel) and Linux (`amd64` and `arm64`); on Windows the runner runs the Linux build inside WSL2.

| System | Download |
|---|---|
| macOS | `wardyn-runnerd.pkg`: `wardyn-runnerd` and the `wardyn` CLI, both on `PATH` |
| Linux, WSL2 | `wardyn-runnerd-linux-<arch>` (`amd64` or `arm64`) and `wardyn-runner-units.tar.gz` (its `runner/install.sh`), with the CLI's `wardyn-linux-<arch>` beside them |

On a computer that is not a runner, download `wardyn-<os>-<arch>` alone.

| Who | Run |
|---|---|
| The person | `wardyn runner setup --pool Laptop --default`, after `wardyn login https://wardyn.example.com` ([`wardyn runner setup`](#wardyn-runner-setup)) |
| The person, by hand | `WARDYN_TOKEN=<your personal API token> wardyn-runnerd setup --org https://wardyn.example.com --token-file ./registration-token --claim --pool Laptop --default` |
| Device management (MDM) | Push the binary and run `wardyn-runnerd setup --org https://wardyn.example.com --token-file ./registration-token` without `--claim`. The person claims later in *Settings → My runner*, or with `wardyn runner claim --pool Laptop --default`. |

1. Download the install from the table above, and verify it against the signed `SHA256SUMS` as described in [Verify the release assets](VERIFY.md#5-verify-the-release-assets), running `sha256sum -c --ignore-missing SHA256SUMS` since you hold one file.
2. Save the registration token in a private file. Mint it with `wardyn runner token`, or ask an administrator.
3. Run `chmod +x` on the download (a release download has no exec bit), then the command above as yourself, not as root. `runner/install.sh --binary <path>` does both.
4. Without `--claim`, `setup` prints the key fingerprint and how to claim. With `--claim` and no `WARDYN_TOKEN`, it claims nothing and says so; the admin token cannot claim.

- `--claim` uses your own personal API token from `WARDYN_TOKEN`. `--pool NAME` needs `--claim` and `--default` needs `--pool`; both are refused before the token is spent.
- Setup checks the inputs, Docker and the user service manager, and proves with a probe container that a proxy on this engine reaches the relay ([the startup check](#the-startup-reachability-check)). With no image the engine has yet, that proof waits for the organisation's answer, after the token is spent; a refusal then needs no new token.
- It accepts `--name`, `--proxy-image`, `--relay-listen`, `--relay-host-target`, `--internal-network`, `--trusted-ca-file`, `--org-ca-file` and the limit flags of `register`. At a terminal it asks for each limit not given; with output sent to a file it asks nothing.
- A release binary uses `ghcr.io/cjohnstoniv/wardyn-proxy:<version>` without pinning it, so replacing the binary moves the proxy too. A named image is pinned and kept by a rerun. Installs from before 0.9.3 pinned the release image: run setup once after replacing the binary. A development build without `--proxy-image` uses the organisation's answer and refuses when there is none.
- Rolling a runner back to 0.9.2 after it ran anything under 0.9.3 needs its state directory cleared (0.9.3 records a captured-output flag for an ordinary run, which 0.9.2 refuses to read), so it registers and is claimed again; rolling back from a later release to 0.9.3 keeps its identity and run state, but let the runner reconnect until its audit spool is empty first: a spooled decision written by a later release may fail 0.9.3's integrity check.
- `setup` installs no CLI: the `wardyn` CLI is yours, installed before the runner (the macOS `.pkg` links it into `/usr/local/bin`). `setup` points it at the organisation, in `cli.json` beside the runner's settings. The file holds the URL and nothing secret, and an existing URL is kept.
- The CLI uses `--url`, else `WARDYN_URL`, else that file, else `http://localhost:8080`. On any other computer, run `wardyn login https://wardyn.example.com` once. A refused connection with none of the three set says so and names that command.
- A claim that fails after the service started says "the runner is installed and running but not claimed into place" and names `wardyn runner claim --pool <name>` to finish.
- `deploy/runner/install.sh` is a thin wrapper: it finds a binary (`--binary`, beside the script, or on `PATH`), runs a private executable copy and passes every other argument to `setup`. It ships in `wardyn-runner-units.tar.gz`.

| System | Service | Settings | Logs |
|---|---|---|---|
| Linux | systemd user unit `wardyn-runnerd.service` | [`runnerd.json`](#the-runners-settings-file), mode `0600` | `journalctl --user -u wardyn-runnerd` |
| macOS | LaunchAgent `com.wardyn.runnerd`, from login | [`runnerd.json`](#the-runners-settings-file), mode `0600` | `~/Library/Logs/wardyn/runnerd.log`, rotated at 10 MiB with `.1` to `.3` kept |

Both run `serve --config <path to runnerd.json>` and hold no setting themselves. The LaunchAgent also passes `--log-file`: launchd cannot rotate a LaunchAgent's output and `newsyslog` needs root, so `serve` writes and rotates that log itself, 40 MiB at most while rotation succeeds; a failed rotation lets it grow until the next one succeeds. launchd's own output, a panic or a failure before `serve` opens its log, goes to `runnerd.crash.log` beside it. `serve` moves a crash log over 1 MiB to `runnerd.crash.log.1` when it starts, so the log is bounded at each start, not held to a hard cap. `wardyn runner upgrade` and `wardyn-runnerd setup` rewrite the LaunchAgent with the flag; a log an older runner left over 10 MiB moves to `runnerd.log.1` when the new one starts. An older binary put back by hand under the new LaunchAgent does not know `--log-file` and fails at every start: go back with `wardyn runner upgrade --version <old>`, which runs that release's setup and so rewrites the LaunchAgent for it. Both restart `serve` after a crash. On Linux the unit runs while you are logged in; run `loginctl enable-linger $USER` to keep it running after logout and from boot. Setup prints that command and never runs it. A `DOCKER_HOST` set when you run setup is written to `docker_host`.

`./install.sh --uninstall` stops the service and removes the unit or agent, the settings file, the record of an unfinished setup (`runner-setup.json`) and the installed `wardyn-runnerd`. It keeps `runner.json` and `runner.key`, and it never removes the `wardyn` CLI or `cli.json`: they are yours, not the runner's. Revoke the runner itself in *My runner*. A service that is already gone is not an error, so running it twice is safe. If it cannot confirm the service stopped (the shell has no route to the systemd user manager or the login's launchd, or the stop fails), it removes nothing, prints why and exits nonzero; run it again from the owner's own login session.

### `wardyn runner setup`

1. Sign in once with `wardyn login https://wardyn.example.com`, or set `WARDYN_TOKEN`. With neither, the command signs you in through the browser itself.
2. Run `wardyn runner setup --pool Laptop --default` as yourself, not as root. It takes `--name`, `--runnerd <file>` and `--artifact-base <url>` too.
3. Run it again to upgrade: no new token is minted, and the runner keeps its identity.

| Step | What it does |
|---|---|
| Runner binary | `--runnerd <file>`, else a `wardyn-runnerd` beside the CLI or on `PATH`, else a download. Each is checked against the SHA-256 this CLI pins, and refused on a mismatch |
| Package runner | The macOS package's `/usr/local/wardyn/bin/wardyn-runnerd` needs no hash while it and its directory are root-owned and nobody else can write them |
| Download | `<base>/v<version>/wardyn-runnerd-<os>-<arch>`. The base is `--artifact-base` (then saved in `cli.json`), the macOS managed preference `ArtifactBase`, the saved one, `/healthz.cli_artifact_base`, else the release |
| Registration token | Minted only when this computer has no runner identity: single use, 1 hour, yours only. It reaches `wardyn-runnerd setup --token-file /dev/fd/3` over a pipe: never on disk, in an argument or in an environment variable |
| Service | `wardyn-runnerd setup --org <url>`, with `--org-ca-file` when `wardyn ca` holds a root for the organisation and the runner binary is 0.10.0 or later. If the flag is missing, check that `wardyn-runnerd --version` answers with such a version. Your shell's environment goes along without the CLI's tokens, `ANTHROPIC_API_KEY` and control-plane secrets such as `WARDYN_AGE_KEY` and `WARDYN_PG_DSN` |
| Claim and pool | The CLI claims the runner with your own credential, then applies `--pool` and `--default` |
| Wait | Up to 60 s for *My runners* to show it connected. Otherwise it prints the runner's last error and, after an upgrade, the line that starts `wardyn-runnerd.previous` |

- `WARDYN_ADMIN_TOKEN` is refused: it mints no token for a person.
- An admin signed in with `wardyn login` gets the server's `self_host_runner` refusal, then a line naming `wardyn login --admin` (1 hour).
- A computer that is already a runner for another organisation is refused, naming both.
- On Windows it refuses: run it inside your WSL2 distribution.
- A failed run leaves nothing to undo: run it again. An unused token expires within the hour; an unclaimed runner lapses after 24 hours.
- To upgrade, see [Upgrading a runner](#upgrading-a-runner).
- Before the first run, check [the policy's `github_token` grant](#before-the-first-run): on a fresh install it is refused on a person's runner until the delivery policy or the grant changes.
- Org runners keep the operator's `--token-file` path.

### `wardyn runner install` and `wardyn runner upgrade`

`wardyn runner install` is `wardyn runner setup` with the runner taken from a signed release instead of the copy this CLI pins. It takes `--version` (this CLI's own release when left out), `--pool`, `--default`, `--name` and `--artifact-base`, but not `--runnerd`. On a computer that already runs a runner it ignores `--pool`, `--default` and `--name` and says so; `wardyn runner upgrade` takes `--version` and `--artifact-base` only. On a computer that already runs a runner it is `upgrade`, so running it again with a newer `--version` upgrades. An install that stopped part way is finished instead: the service, the claim, the pool and the default, then the connection. It uses the `--pool` and `--default` of the first try unless you give others (`--pool ""` drops the pool). Give them again when the first try failed at the download or was made by an earlier CLI. One whose runner connects later counts as finished. Until then `upgrade` names `install`, and refuses while there is no service to upgrade. The choices are in `runner-setup.json` beside `cli.json`, which holds no secret and is removed at the end.

| Step | What it does |
|---|---|
| Download | `SHA256SUMS`, `SHA256SUMS.sigstore.json` and `wardyn-runnerd-<os>-<arch>` from `<base>/v<version>/`, through your proxy settings and the roots `wardyn ca` holds. The base is `--artifact-base` (then saved in `cli.json`), the macOS managed preference `ArtifactBase`, the saved one, `/healthz.cli_artifact_base`, else the release |
| Signature | The bundle must sign `SHA256SUMS` with a certificate for `https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v<version>`, issuer `https://token.actions.githubusercontent.com`, source repository `https://github.com/cjohnstoniv/wardyn`, and carry a transparency-log entry |
| Checksum | The runner's SHA-256 must be the one the verified `SHA256SUMS` lists |
| Swap | `upgrade` runs the verified runner's `setup --org <the service's organisation>`: it stages the file beside the installed one, keeps the old file as `wardyn-runnerd.previous`, renames the new one into place, then restarts the service. A step that fails before the restart leaves the old one running. On Linux that needs a `--version` later than 0.12.0-rc.5: an earlier release's `setup` stops the service first |
| Wait | Up to 60 s for the runner's `status.json` to say a service started after the swap is connected. Otherwise `.previous` is put back the same way, and the command fails naming both versions |

- Verification is offline: the bundle carries the log entry and its inclusion proof, and the CLI embeds the Sigstore public-good trust root. `scripts/refresh-sigstore-root.sh` refreshes that root, and the next CLI release carries it. Nothing calls Fulcio, Rekor or the TUF repository.
- A refused signature, identity, checksum or download leaves the installed runner as it was. There is no fallback to an unsigned download.
- A release without `SHA256SUMS.sigstore.json` fails with "signature bundle missing". Releases before 0.10.0 publish none, so this command cannot install them: use `wardyn runner setup` or the manual check in [Verify the release assets](VERIFY.md#5-verify-the-release-assets).
- A mirror must carry `SHA256SUMS`, its bundle and this platform's runner. A mirror without the runner fails with "asset missing on mirror". The pinned identity means a mirror cannot substitute a binary.
- A runner already at `--version` is left alone, and nothing is downloaded.
- A runner set up with `--no-service` is refused, with the steps to upgrade it by hand: `upgrade` would install a service beside the one you start.
- `wardyn login` and `wardyn whoami` say once a day when this computer's runner is older than its organisation, and name the `upgrade` line. They say nothing about a runner that belongs to another organisation.
- The first CLI has no pin of its own yet: install it from the macOS package after checking it against the signed `SHA256SUMS` (current release packages are signed and notarized; some earlier ones and a build without the signing secrets are unsigned), or over TLS from the release with the `SHA256SUMS` check above. A later pin change, such as a renamed workflow, ships in the next CLI release.

### Upgrading a runner

Upgrade the organisation before its runners. A runner installed with `setup` upgrades by running `wardyn runner setup` again, or the new release's `wardyn-runnerd setup` with the same flags: it renames a new file over its own copy and restarts the service. Installing a new `wardyn-runnerd.pkg` upgrades only a runner the package's managed agent runs (one set up with `register`); it stops that agent first. A `setup`-installed runner keeps its own copy, so a new package alone leaves it on the old version. Never copy a new binary over the running one: on macOS the system can stop a process whose binary is overwritten in place.

A hand-installed macOS LaunchAgent does not get `--log-file`, so its log is not rotated until someone adds `--log-file` to its `ProgramArguments`. `wardyn runner upgrade` to a newer release writes it. On a runner already on the current release, upgrade stops before setup, so run `wardyn-runnerd setup` again or add the flag by hand.

### Before the first run

The shipped default policy ([`examples/policies/default.json`](../examples/policies/default.json), which the wardynd image sets as `WARDYN_DEFAULT_POLICY`; `demo.json` has the same grant) carries an eligible `github_token` grant. The organisation's credential delivery policy (`local_credential_delivery`) holds no row for `github_token` until an administrator writes one, and a class with no row is refused. A run on a person's own runner is then refused at create with `placement_credential` (`422`), for example:

```
ProxyConfig.Policy.EligibleGrants[0]: github_token credential is not delivered to a local runner of trust class personal (delivery policy: refuse)
```

The runner is fine; the run's policy asks for something the organisation does not deliver to it. Either fix lets the run start:

| Fix | Who | How |
|---|---|---|
| Deliver the token through the organisation | A security administrator | In *Governance → Runner credentials* (or `PUT /governance/credential-delivery`) set `github_token` to `via_org`. The token stays in the organisation, which uses it through its egress for the run ([the delivery table](operations/hybrid-laptops.md#resident-credentials-and-posture)). A deployment that holds changes for a second person holds this one too |
| Drop the grant | Whoever owns the policy | Remove the `github_token` entry from `eligible_grants` in the policy the run uses. For the deployment default, edit the file `WARDYN_DEFAULT_POLICY` names and restart `wardynd`, which reads it once at boot. The run then has no GitHub token |

## The runner's settings file

`runnerd.json` holds the runner's settings, each under a name and with a default, so one file shows what the runner runs with. It is at `<user configuration directory>/wardyn/runnerd.json` (`~/.config/wardyn` on Linux, `~/Library/Application Support/wardyn` on macOS), mode `0600`. `setup` writes it, `serve --config <path>` reads another, and the service definition holds only the binary and that path.

| Field | Default | Environment twin | Flag |
|---|---|---|---|
| `org_url` | none | | `--org` |
| `state_dir` | the user configuration directory's `wardyn/runner` | | `--state-dir` |
| `docker_host` | the engine the docker CLI's context names | `DOCKER_HOST` | |
| `proxy_image` | the organisation's answer, else this release's image | `WARDYN_PROXY_IMAGE` | `--proxy-image` |
| `proxy_image_mirror` | none | | |
| `relay_listen`, `relay_host_target` | probed | `WARDYN_RELAY_LISTEN`, `WARDYN_RELAY_HOST_TARGET` | `--relay-listen`, `--relay-host-target` |
| `internal_network` | `wardyn-internal` | `WARDYN_INTERNAL_NETWORK` | `--internal-network` |
| `trusted_ca_file` | none | `WARDYN_TRUSTED_CA_FILE` | `--trusted-ca-file` |
| `org_ca_file` | none | `WARDYN_ORG_CA_FILE` | `--org-ca-file` |
| `upstream_proxy` | none | `WARDYN_UPSTREAM_PROXY` | `--upstream-proxy` |
| `runner_proxy`, `runner_no_proxy` | none | `HTTPS_PROXY`, `NO_PROXY` | |
| `recording_store` | `pg` | `WARDYN_RECORDING_STORE` | `--recording-store` |
| `local_model_port` | none | `WARDYN_LOCAL_MODEL_PORT` | `--local-model-port` |
| `drive_root` | none | `WARDYN_DRIVE_ROOT` | `--drive-root` (also `setup --drive-root`) |
| `substrate` | `docker` | | `--substrate` (on `serve` and `doctor`) |

- A setting comes from the first of these that has it: the flag, the managed preference (macOS profile), the environment, the file, the default. While the profile sets `lock_security_settings`, a security setting the profile holds comes from the profile first, and a flag or environment variable that disagrees with it refuses the start ([ENV.md](ENV.md#wardyn_proxy_image)).
- `drive_root` lists the folders a drive bound to this runner, or a bound folder, may mount from, with everything under each. Unset, the runner advertises no `allowed_roots` and the organisation refuses drives on it. Each is an absolute, cleaned path below `/`. In `runnerd.json` it is a JSON array, `"drive_root": ["/Volumes/team-share", "/srv/x"]`; the `DriveRoot` managed preference is an array of strings; `WARDYN_DRIVE_ROOT` separates paths with the OS path-list separator (`:` on Linux and macOS); `--drive-root` is repeatable and, when given, wins over the other three. `serve` refuses a bad value from any of them, naming it. It applies to the Docker substrate only. See [User drives](operations/user-drives.md).
- `substrate` is where runs execute: `docker`, `k8s` or `folders`. A file from before the key, or one that leaves it out, means `docker`. `serve` and `doctor` read it when `--substrate` is not given, so a `drive_root` on a folders or Kubernetes runner fails in `doctor` as it does in `serve`. Setup does not write it and keeps what you added.
- `local_model_port` lists the ports, comma-separated, of a model server on this computer that runs here may use, such as `11434`. Unset, no run uses it. See [Local model server](OPERATIONS.md#on-a-persons-own-runner).
- A `proxy_image` in the file is a pin: `serve` keeps it. `proxy_image_mirror` is a repository without a tag, such as `registry.example/wardyn-proxy`: `serve` pulls the tag the organisation names from it.
- The file never holds a credential. A proxy URL with a user name or password is refused where it is read, with the variable to set instead.
- `serve` checks the file at every start and refuses an unknown field or a bad value by name. An absent default file is fine; a `--config` that does not exist is not.
- `setup` rewrites what it owns (`org_url`, `state_dir`, `docker_host`, `internal_network`, the relay pair, `trusted_ca_file`, `org_ca_file`, the proxy `setup` carried, a named `proxy_image` and, when `--drive-root` is given, `drive_root`: the new list replaces the old) and keeps the rest, so a mirror or a proxy you added survives a rerun.

An install from before the file keeps working: its environment file or LaunchAgent is still read, and the environment outranks the file. Run `setup` again to move those settings into `runnerd.json` and out of the LaunchAgent, which every local account can read.

## Check a runner's connection

`wardyn-runnerd doctor` runs read-only checks in order and prints one line per stage: `ok`, `FAIL` or `skip`. A failing stage names the setting to change. It exits 0 when no stage failed and 1 otherwise, and `--json` prints the same stages as data.

| Stage | Checks | A failure names |
|---|---|---|
| `config` | Shown only on failure: `runnerd.json` loads, as `serve` loads it, with no unknown field or bad value | the field the line names |
| `trusted-ca` | The CA bundle loads, as `setup` checks it, and warns of an expired or writable file | `WARDYN_TRUSTED_CA_FILE` |
| `org-ca` | Shown only when set: the bundle of roots this runner's own connection to the organisation trusts loads | `WARDYN_ORG_CA_FILE` |
| `org-url` | The organisation address is HTTPS, as `setup` requires, and where it came from | the organisation address (`--org`, the `OrgURL` managed preference, or `org_url` in `runnerd.json`) |
| `dns` | The name resolves; with a proxy, the proxy's name | the organisation address (as for `org-url`) or `HTTPS_PROXY` |
| `proxy` | The route in effect, as Go resolves `HTTPS_PROXY` and `NO_PROXY` | `HTTPS_PROXY` |
| `tls` | The handshake: the issuer presented and the trust store that verified it (`system` or `WARDYN_TRUSTED_CA_FILE`); a proxy's 407 or 403 | `WARDYN_TRUSTED_CA_FILE`, `HTTPS_PROXY` |
| `healthz` | `/healthz` answers as Wardyn, and the server version | the organisation address (as for `org-url`) |
| `wire` | The runner stream's WebSocket upgrade gets through every proxy and gateway on the route (101); a proxy or gateway that strips it | the organisation address (as for `org-url`), `HTTPS_PROXY` |
| `engine` | The engine answers at `DOCKER_HOST`, and its version | `DOCKER_HOST` |
| `proxy-image` | The image is on the engine or in its registry; a pinned image of another release than the organisation's is a version-skew failure | `WARDYN_PROXY_IMAGE` |
| `relay` | The relay address is allowed and a probe container reaches it, through `setup`'s own check; the proxy network exists | `WARDYN_RELAY_LISTEN`, `WARDYN_INTERNAL_NETWORK` (missing network) |
| `drive-roots` | Shown only when set: the drive roots in effect and where they came from (`--drive-root` is not read by `doctor`; the managed preference, the environment or `runnerd.json` is), or the refusal `serve` would give for the substrate in `runnerd.json` or `doctor --substrate` (all [folder-share settings](operations/hybrid-laptops.md#sharing-a-folder-the-settings)) | `drive_root` |
| `guest-agent` | macOS VM runners with a base only: how the last tools update signed the guest agent. FAIL when it went in signed ad hoc, which loses Full Disk Access at each tools update, with why each signer failed; OK when this Mac's cert signed it. Whether the base trusts the cert is shown for information only | the next tools update; `tools-update.log` |
| `folder-shares` | macOS VM runners with a base only: whether a folder can be shared into a run. OK when a drive root is set and the base last read Full Disk Access for the guest agent as allowed; otherwise a skip naming the missing setting (no drive root, Full Disk Access refused or not read, or, for a guest agent signed ad hoc, a tools update since the reading). A guest agent signed on this Mac keeps the reading through an update, so it is shown as the base last read it. It cannot read the organisation's workspace roots | `drive_root`; `macos-vm edit-base` |
| `service` | The installed service, and on Linux whether systemd reports it running | |
| `status` | The state and last error the service recorded in `status.json`, and the stage it stopped at | `WARDYN_RUNNER_STATE_DIR`, or the setting of that stage |

- Each setting is read as `serve` resolves it: a flag, the managed preference, the environment, then `runnerd.json`, where `setup` records them. The environment is the service's (the definition of a setup before `runnerd.json`), else this shell's. The flags are `--org`, `--state-dir`, `--proxy-image`, `--relay-listen`, `--relay-host-target` and `--trusted-ca-file`. The organisation address alone takes the `OrgURL` managed preference (macOS, set by an MDM profile) after `--org` and before the recorded settings; the line shows which one it came from.
- It writes nothing and changes no setting. It never creates the proxy bridge, never pulls an image and never connects to the organisation as the runner.
- The `wire` stage asks the organisation's runner stream route for a WebSocket upgrade as no runner and hangs up, and that probe counts against the runner handshake rate.
- The relay stage starts one throwaway container, removed afterwards, and only when the proxy image is already on the engine; otherwise it says `skip`.
- Names are shown and values are not: no token, password or proxy credential appears in either format, and a proxy is shown as its host and port.
- Beside the link state and last error, `status.json` in the state directory holds `stage` and `stage_at` (the stage above that the last failed connect or start stopped at, and when; empty once connected or after a clean shutdown, kept after a refusal at start until a connect succeeds), `start_refusal` (the latest start refused with no stage, such as an invalid `--local-attach` value, with its time; it stays through a failed connect, a stop and the next start, and doctor fails the status stage until a start connects) and `relay` (`reachable` or `unreachable`; absent when no relay is probed). It holds no token, key or proxy credential.
- The proxy stage routes by the `HTTPS_PROXY` and `NO_PROXY` the runner's connection uses: the environment's, else `runner_proxy` and `runner_no_proxy` in `runnerd.json`. When they come from this shell and a service is installed, the line says the service does not receive them ([a runner behind a corporate proxy](#a-runner-behind-a-corporate-proxy)).
- `wardyn doctor` runs the same network stages for the CLI, adds who `/api/v1/me` says you are, and runs this command's engine, image and relay stages when a runner is installed on the computer. Its `runner-exits` stage then fails when the organisation parked any of the runner's exit receipts, and is skipped for a revoked runner ([runner-offline.md](runner-offline.md)).
- `wardyn-runnerd setup` runs the `trusted-ca`, `org-ca` (when set), `org-url`, `dns`, `proxy`, `tls`, `healthz`, `wire`, `service` and `status` stages first, against the settings it is about to install, and prints their lines. The proxy stage routes by the `HTTPS_PROXY` and `NO_PROXY` the service will get (this shell's, without a user name or password, else the earlier setup's) and not by this shell's own, and says so. When this shell's `HTTPS_PROXY` names that same proxy host and port with a user name and password, the check sends that credential to that proxy and nowhere else and never prints it; setup warns that the service needs it through the drop-in below. A proxy that answers 407 to a check with no credential stops setup, with a message that points at the drop-in; on Linux, if `runnerd-proxy.env` already exists beside `runnerd.json`, that 407 is a warning instead, because setup assumes the service gets the credential from it (setup checks that the file exists and never opens it, and has not verified the credential). A failed `org-url`, `dns`, `proxy`, `tls`, `healthz` or `wire` stage stops it before the token is spent, with the message `doctor` prints; a failure of any other stage is a warning. `healthz` stops it only for a proxy's 407, a redirect, an answer that is not Wardyn's health report or no connection: the runner never calls `/healthz`, so a plain 404, 403 or 5xx there is a warning, and `wire` and the registration decide. Its engine and relay checks are the ones `doctor` runs.
- The runner's last error also reaches the organisation once it connects ([what the organisation sees](#what-the-organisation-sees-when-a-runner-cannot-connect)).

## What the organisation sees when a runner cannot connect

A runner keeps why it could not connect, or could not start, and reports it the next time it connects. The runner's read (`GET /api/v1/me/runners/{id}` for its owner, `GET /api/v1/runners/{id}` for administrators) shows the last report.

| Field | Holds |
|---|---|
| `offline_summary` | The first and last failure, the stage of the last one (a doctor stage name: `dns`, `proxy`, `tls`, `healthz`, `identity`, `engine`, `proxy-image` or `relay`) and a short reason |
| `relay_status` | A Docker runner's last relay check: `reachable` or `unreachable`, since when, and why |
| `parked_exits` | How many of the runner's exit receipts the organisation parked ([runner-offline.md](runner-offline.md)); recorded by the organisation, absent for none |

- `offline_summary` and `relay_status` are runner-reported, and absent until a runner of this release reports them. An older runner sends neither, and an older server ignores both.
- The reason never holds a credential: the runner removes the user and password of any URL and its own proxy password, and the server removes any URL's user information again. It is cut to 256 bytes, ending in `…` when it was longer; the runner logs an unreachable relay's whole reason.
- A refusal at start (`engine`, `proxy-image`, `relay`) is kept in the state directory, so it reaches the organisation once a later start connects. A runner that never connects reports nothing.
- One report per runner is kept, replaced by the next. The server stores at most one every 10 seconds per runner: a newer report inside that gap is dropped, and the runner does not send it again. Each stored report writes a `runner.offline_summary.record` audit row.
- While serving, a Docker runner checks its relay again on every reconnect and every 5 minutes, without starting a container. The check covers three things: the engine answers, the bridge holds the relay's bind address, and each relay listener accepts a dial from the host side. It does not see a host firewall that drops traffic from containers to the host. On a VM-backed engine the bind is loopback, so the check proves only that the listener is alive. With no run since the runner started, it checks only the engine. A relay that stops answering logs `run relay unreachable` (`warning=relay_unreachable`) and reports `unreachable`; the warning clears when it answers again.

## A runner behind a corporate proxy

Several settings keep a runner working behind a proxy that inspects TLS. Each has a field in `runnerd.json`; `setup` writes the ones marked `setup` in the table. A service started by systemd or launchd does not inherit the shell's exports, so a proxy variable set in a shell never reaches it.

| Field (or variable) | For | Written by | Without it |
|---|---|---|---|
| `runner_proxy` and `runner_no_proxy` (or `HTTPS_PROXY` / `NO_PROXY`) | The runner's own connection to the organisation | `setup` carries the shell's, without a user name and password; or you, in `runnerd.json` | Registered, never connected |
| `trusted_ca_file` (or `WARDYN_TRUSTED_CA_FILE`) | An inspecting proxy's root | `setup --trusted-ca-file` | Certificate errors that name an unknown issuer |
| `upstream_proxy` (or `WARDYN_UPSTREAM_PROXY`) | The runs' egress | You, in `runnerd.json` | Runs reach nothing outside |
| `proxy_image` and `proxy_image_mirror` (or `WARDYN_PROXY_IMAGE`, `_PINNED`) | A mirror of the proxy image | `setup --proxy-image` writes the pin; you write the mirror | `serve` waits for the image and tries again, logging each failure with the time of its next try, and goes on once it is pulled; a pin has to be moved on each organisation upgrade |
| `docker_host` (or `DOCKER_HOST`) | A non-default engine socket | `setup` | `serve` refuses at startup: the engine is not reachable |
| `relay_listen` / `relay_host_target` (or `WARDYN_RELAY_LISTEN` / `_HOST_TARGET`) | The relay pair | `setup` pins what its probe proved | `serve` refuses at startup: the relay is unreachable |
| `org_ca_file` (or `WARDYN_ORG_CA_FILE`) | A root for the runner's own connection to the organisation only | `setup --org-ca-file` | Certificate errors on that connection |

`setup` carries `HTTPS_PROXY` and `NO_PROXY` (and their lowercase forms) from the shell it runs in, into `runner_proxy` and `runner_no_proxy` in `runnerd.json`.

- It prints the names it carried, never the values, and adds no `NO_PROXY` default.
- It refuses a proxy URL with an `@` after the first `/`, `?` or `#`, since that could be part of a password. Remove the path and query, or write those characters in a password as `%2F`, `%3F` and `%23`.
- It removes a user name and password from a proxy URL and warns, naming the variable. A proxy that needs them refuses the runner.
- `HTTP_PROXY` is not carried: the runner's connection to the organisation is HTTPS.
- A rerun from a shell that sets no proxy address keeps the addresses in the file. A shell that sets only `NO_PROXY` keeps them and replaces the exclusion list.
- `ALL_PROXY` is not carried, and the runner's connection does not read it. Setup warns when it is set: set `HTTPS_PROXY` instead.
- `runner_proxy` takes `http`, `https`, `socks5` or `socks5h`, or a bare `host:port`, read as `http`.

A proxy that needs a user name and password cannot go in `runnerd.json`: the file refuses a URL with one and names the variable to set. To give the service a proxy with a credential:

1. On Linux, write `~/.config/wardyn/runnerd-proxy.env`, mode `0600`, holding `HTTPS_PROXY=http://user:pass@proxy.example:3128` (and `NO_PROXY` if needed). The environment outranks the file.
2. Run `systemctl --user edit wardyn-runnerd` and add `[Service]` with `EnvironmentFile=%h/.config/wardyn/runnerd-proxy.env`. A drop-in survives a rerun of `setup`, which rewrites the unit and `runnerd.json`.
3. Run `systemctl --user restart wardyn-runnerd`.
4. On macOS the LaunchAgent has no place for a credential: run the runner with `setup --no-service` and start it from a script of your own that reads the proxy from a file only you can read.

- Never put a proxy URL that holds a credential in the LaunchAgent: the plist is mode `0644`, readable by every local account.
- Every runner behind one proxy shares one address at the organisation's ingress: see [Behind a shared ingress](operations/hybrid-laptops.md#behind-a-shared-ingress).

### A proxy image mirror

A runner offers traced runs and run inputs only on a proxy image it can prove is its own release's. A mirror's copy named by tag proves nothing, so name it by digest.

1. Read the release's digest: `docker buildx imagetools inspect ghcr.io/cjohnstoniv/wardyn-proxy:<version> --format '{{json .Manifest.Digest}}'`, and check it as [VERIFY.md](VERIFY.md) says.
2. Copy that image to the mirror with its digest unchanged, and confirm it: `docker buildx imagetools inspect registry.example/wardyn-proxy@sha256:<digest>`.
3. Pin it: `wardyn-runnerd setup --proxy-image registry.example/wardyn-proxy@sha256:<digest>`.

- The digest may be the multi-platform index's or one linux platform's manifest.
- A runner carries only its own release's digests: move the pin when you upgrade the runner.
- A mirror that pulls one platform and pushes it again writes a new manifest, so the digest changes. The runner still accepts that copy when you pin it by its own digest: it reads the image's manifest from the mirror (never a layer) and compares the image config digest with the ones its release stamped, which a pull and push keeps. Name that digest in `--proxy-image`. A tag is never enough, and an image built from other content, whose config differs, stays refused.
- That read is anonymous unless the runner's environment sets `WARDYN_REGISTRY_AUTH_FILE` to a Docker `config.json`-style file (credential helpers are not run); the same setting wardynd's image admission reads. `setup` does not write it into the service. On Linux, keep the file readable only by you (mode `0600`), run `systemctl --user edit wardyn-runnerd` and add `[Service]` with `Environment=WARDYN_REGISTRY_AUTH_FILE=%h/.config/wardyn/registry-auth.json` (a drop-in survives a rerun of `setup`, as for the proxy above), then `systemctl --user restart wardyn-runnerd`. On macOS the LaunchAgent is rewritten by `setup`: run the runner with `setup --no-service` and set the variable in the script that starts it. The runner uses it only for this image's manifest reads: a credential goes only to the registry host the file names and, over HTTPS, to the token service that registry's challenge names (which can be another host), never to another host a redirect leads to, and the token asked for is pull on that repository alone. The engine's own pulls keep the engine's login, and nothing of the file is logged. A mirror that needs a login and has none here leaves the image unproven, with cause `registry_unreachable`. The read uses the host's trusted roots, is over HTTPS only, and never reaches a mirror on a loopback or link-local address (cause `manifest_unusable`, not read again). For an index, the runner reads every image entry (at most 8) and each must hold one of the release's image configs, because a runtime may pick any entry its own platform matching allows (an arm64 variant fallback, say); the index must also list the platform the runner pulls on (its Docker engine's, or `--arch` on Kubernetes), not the computer's own. It refuses an index that lists a platform twice (variant included), an entry with no platform, an entry that is not an image manifest, and a manifest whose media type and fields disagree (an index that names a config, an image that lists entries). Only an attestation entry (reference type `attestation-manifest` on platform unknown/unknown) is left out of that count. Each manifest read must hash to the digest asked for, and the engine still checks what it pulls. While the mirror is unreachable the image stays unproven and the runner tries again, until the runner stops or is moved to another image, which ends the earlier image's reads; the log says `the proxy image is proven to be this release's` with the rule (`stamped_manifest_digest` or `stamped_config_digest`) and the digests, or `is not proven` with a cause: `tag_only`, `config_not_release`, `platform_missing`, `platform_ambiguous`, `no_registry_client`, `registry_unreachable` (a 404, a login the file does not satisfy, a timeout or a transport error: read again) or `manifest_unusable` (a body that is not JSON or is too large, bytes that are not the digest asked for, a shape this check does not accept, a mirror it will not contact: not read again).
- A runner before 0.11.0-rc.12 carries no digests and refuses a digest pin: upgrade it first, or name the image by tag.
- At startup, a runner that cannot prove its image logs `its proxy image is not provably this release's`, with the reference to pin.
- The Kubernetes runner image carries the release's digests from 0.11.0-rc.13, as wardynd does. A runner built from source and the organisation's own proxy image carry none: they need `ghcr.io/cjohnstoniv/wardyn-proxy` by tag.

### A runner that never connected

The console shows a runner that registered but has not connected as Offline. Read its log on that computer: `~/Library/Logs/wardyn/runnerd.log` on macOS, `journalctl --user -u wardyn-runnerd` on Linux.

| Log line | Says |
|---|---|
| `runner's connection to the organisation` | At startup: `route=direct` or `via proxy host:port (HTTPS_PROXY)`. |
| `runner connection to the organisation failed` | The error, and a `hint` for an untrusted or mismatched certificate (the subject and issuer presented), a proxy that refused (its host and port) or a name that does not resolve. |
| `runner still offline, retrying` | Once a minute: `offline_for`, `last_error` and `last_error_age`, the last attempt's error and how long ago it ended, and `waiting_on`, the step the current attempt is on (`dial`, `authenticate`, `org_pending`, `inventory`, `replay`, `before_ready` or `retry_wait`). |
| `the trusted CA file …` | A certificate in `--trusted-ca-file` that expired or is not a CA, or a file another account can change. The file is still used. |

- Docker, the CA file, the proxy image and the relay are each checked before the first connection. A refusal there appears at the top of the log, and the service restarts and repeats it. A proxy image that cannot be pulled is the exception, whether it is missing, the registry refuses access, or the network fails: the runner stays up and retries (about 15 s, 30 s, 1 minute, 2 minutes, then every 5 minutes), and `wardyn-runnerd doctor` shows the next try.

