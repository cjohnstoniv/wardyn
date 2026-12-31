> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Managed laptops: client-mode runners

- In 0.9 a laptop joins an org as a **client-mode runner**: it runs `wardyn-runnerd`, not a control plane, and the person who owns it claims it.
- A run is placed on it through one of its owner's user pools: see [Runner pools](runner-pools.md).
- Set it up with `wardyn-runnerd setup`, one command that installs the per-user service: see [Set up a runner](../runner-registration.md#set-up-a-runner).
- A cluster can be an organisation's runner instead of a laptop: see [Organisation runners in a Kubernetes cluster](k8s-runners.md).
- Design: [docs/design/0.9/PLAN.md](../design/0.9/PLAN.md). Org enrolment of a full daemon (`WARDYN_ORG_URL`) still works in 0.9, logs a deprecation warning at boot, and is removed in 1.0; see [Legacy org enrolment](#legacy-org-enrolment-deprecated).

## Where each thing lives

| Concern | Org | Laptop |
| --- | --- | --- |
| Scheduling, placement, the ceiling | Yes, the only scheduler | Nothing decides locally |
| Credentials | Held in the org; the laptop can use a `via_org` credential for a run's life | The person's own, and `runner_resident` values of four classes (`env_secret`, `file_secret`, `ssh_key`, `git_pat_helper`), held in the runner's OS keystore for the run |
| A `via_org` credential's requests | The org re-checks each one and injects the credential on a TLS leg it dials itself | The proxy forwards them through the relay; it never holds the value, but sees the request in plaintext |
| Audit | The org is the only writer; every local run is an org run record | The runner carries bytes and spools rows while offline |
| Control plane, Postgres, OIDC client, `age.key` | Yes | None of them |
| Sandbox, proxy sidecar, local Docker | No | Yes, driven through `wardyn-runnerd` |
| The runner's private key | Never seen | `runner.key`, `0600`, never leaves the host |

- Azure DevOps: connected at the org; on a local run only the person's own PAT is used directly, see [Azure DevOps on a laptop runner](../AZURE-DEVOPS.md#on-a-laptop-runner-local-placement).
- The run page and the [`run.create` audit row](../AUDIT-ACTIONS.md) name the placement, pool and runner a run ran on; a run from before 0.9.1 reads "Not recorded".
- A provider sign-in is never placed on a self-hosted runner, and sandbox creation refuses one bound to a runner.

## Requirements

- `setup` and `serve` find the relay address and prove it with a probe container on Docker Desktop, Rancher Desktop (dockerd) and other VM-backed engines; Rancher Desktop's containerd mode is unsupported. See [Requirements](../runner-registration.md#requirements). There is no native Windows binary.
- The default laptop storage driver (overlayfs on Docker Desktop, Colima and Rancher Desktop) cannot cap a run's disk, so `disk_mib` is not enforced there; `setup` says so.
- On a VM-backed engine `setup` measures the VM's free disk with the proxy image (`wardyn-proxy -disk-free /`). `--total-disk` overrides it, and is needed when the probe cannot run.
- The full list, and why `serve` refuses to start: [Requirements](../runner-registration.md#requirements).

## Resident credentials and posture

> [!NOTE]
> A runner holds four classes as `runner_resident` in its OS keystore: `env_secret`, `file_secret`, `ssh_key` and `git_pat_helper`. Its proxy holds a fifth, `ado_minted_pat`, in memory only; it is not put in the sandbox. Others are refused as `runner_resident`.
>
> With `WARDYN_RUNNER_SECRET_PLACEHOLDERS` on (on by default), a host-bound `env_secret` or `file_secret` is not held when it meets the placeholder limits (see [POLICIES.md](../POLICIES.md)); otherwise it is held as before. When it is not held, the runner gets a placeholder, which the organisation fills (`via_org`).
>
> A refusal is `runner_posture_unmet` when the run's confinement floor or the runner's posture misses the class's requirement, otherwise `placement_credential`. Whoever controls the laptop as root can read a value while the runner holds it, so erasure is best-effort and never promised.

| Credential class | Modes |
| --- | --- |
| `env_secret`, `file_secret`, `ssh_key`, `git_pat_helper`, `bedrock_role_credentials` | `runner_resident` or `refuse` |
| `api_key`, `bedrock_bearer`, `aws_sso_bearer`, `azure_foundry_token`, `git_pat_broker`, `ado_minted_pat` | `via_org`, `runner_resident` or `refuse` |
| `github_token` | `via_org` or `refuse` |
| `cloud_sts` | `refuse` only |
| `oauth_subscription` | `own` only: the person's own sign-in |

- `via_org` does not carry an MCP server's header credential: a run whose MCP server uses one the organisation shares is refused on your runner (`placement_credential`).
- An MCP server or Bedrock provider that sends your organisation's run identity runs only on the organisation's remote-hosted runners: no runner relays its token mint.
- A run carrying one is refused on any runner, your own or your organisation's self-hosted one, at Review, preflight and create (`placement_credential`), naming every such server or provider. A key or `custom_endpoint` provider sending it is named the same way.
- An admin can set a credential class to `runner_resident` with a `require_posture` (`mdm_managed`, `disk_encrypted`, `os_min`). It is judged once the run has its runner: a laptop that misses it ends the run at dispatch.
- A claimed laptop runner's trust class is `personal`. A security operator can mark it `managed_device` (`wardyn runner trust <runner-id> managed_device --reason "<why>"`, held for a second person under four-eyes); the runner itself never sets it.
- The delivery policy's `by_trust` sets a class's mode for one trust class, so `runner_resident` can be limited to `managed_device` runners. `via_org` is never set per trust class.
- The runner reports its posture when it connects and again when it changes. A root-owned posture file from your MDM wins over the runner's own probe: `/etc/wardyn/posture.json` on Linux and `/Library/Application Support/Wardyn/posture.json` on macOS.
- A runner keeps a delivered value in the OS keystore for the run (Secret Service; on macOS the Keychain, written over stdin) and deletes it at run end, reporting each delete (`runner.resident.erase`). On a computer whose root user is the developer, erasure is best-effort, never promised. A runner with no keystore refuses (`runner_keystore_unavailable`).
- **When the keystore copy goes.** The cap is the earliest of the run's lifetime cap, the run's end and 24 hours after delivery.
  - **From the cap on, nothing can read the value.** The runner refuses to read it, a revive is refused, and the proxy stops answering for an SSH key or git token.
  - **Deleting the bytes is best-effort, with retry.** Normally the runner deletes the copy when the run ends, or at its next minute sweep after the cap. In four cases the delete lands later:
    1. a keychain call is busy or stuck at the cap (for example, a macOS keychain prompt waiting for a click). The copy is deleted at the first sweep after the call returns;
    2. the delete keeps failing. It is retried every minute;
    3. the runner daemon is stopped at the cap. The copy is deleted when it next starts;
    4. the runner is offline when the run ends. The copy is deleted when it reconnects, or at the cap, whichever comes first.
  - Wardyn cannot guarantee that bytes are physically gone from a computer the developer controls.
- A value already inside the sandbox or the running proxy stays there until the run ends.
- A key or token already handed to the sandbox stays valid at the forge until you rotate it.
- On macOS a value over about 3 KB is refused.
- A runner older than 0.9.3 is refused a run that needs a resident credential (`placement_credential`).
- A grant that requires approval is never `runner_resident`.
- `git_pat_helper` applies only with `WARDYN_GIT_PAT_BROKER=off`. Turning the broker on refuses new runs, dispatches and revives that would need one.
- A git token for an Azure DevOps host is never `runner_resident` (`placement_credential`).
- `ado_minted_pat` also needs the connection's opt-in:
  - as `runner_resident`, its `runner_resident` and a person's own runner. The runner's proxy fetches the per-run token from the organisation at most 15 minutes apart, and a refused fetch revokes it;
  - as `via_org`, its `runner_via_org` and a runner of known trust class, on 0.10.1 or later. The runner never holds the token.
  - See [Azure DevOps on a laptop runner](../AZURE-DEVOPS.md#on-a-laptop-runner-local-placement).
- A run's Azure DevOps token delivered `via_org` is judged again when the connection's `runner_via_org` switch, token mode or disabled flag, the delivery policy, or the runner's posture changes ([Azure DevOps](../AZURE-DEVOPS.md#via-the-organisation-via_org)).
  - A withdraw revokes the run's tokens, and a write that withdraws also restarts this server replica's organisation proxy for the run, ending its open `via_org` requests.
  - A change of the runner's trust class does not affect it.
- A paused run's requests through the organisation (`via_org`) are refused `409 run_paused` until it is resumed, for every `via_org` grant.
- A `require_posture` on a class whose mode is not `runner_resident` (or `via_org` for `ado_minted_pat`) is refused when the policy is saved (`credential_delivery_invalid`).
- On Linux the Secret Service needs a login session bus (`DBUS_SESSION_BUS_ADDRESS`, or the user bus socket under `/run/user/<uid>`), so a system service with no login session has no keystore.
- Posture is self-reported, and a run with a CC3 floor never takes a resident credential.
- Placement judges the posture on record, the runner's last report, however old. A change on the laptop counts once the runner reports it: at every connect and within 15 minutes of a change.
- A runner that has not reported posture misses every `require_posture` (`runner_posture_unmet`). A class with no `require_posture` places on any runner, one that has never reported posture included; to demand a report, set at least one requirement.
- `os_min` must name every OS a runner may run: a runner on an OS it leaves out misses it.

### Device posture

Wardyn does not attest a laptop. It has three checks, each weaker than it sounds:

- **The trust mark** (`managed_device`): a security operator, with a second person approving, said this runner is a company-managed device. Check that against your MDM inventory. The runner cannot set it.
- **The posture file** from your MDM is root-owned and wins over the runner's own probe, but root on the laptop can rewrite it.
- **`require_posture`** compares the runner's last report to a class's requirement. It gates only `runner_resident` credentials.

Not checked: an MDM device certificate, Apple Managed Device Attestation, or a TPM quote. A runner registers with a token, not proof of the device.

`runners.require_managed_device` (super admin: `PUT /api/v1/runners/settings {"require_managed_device": true}`) refuses a new local run unless the pool has a `managed_device` or `org_cluster` runner. A pool of only `personal` runners answers `runner_trust_required`. Off by default, so an install that does not set it places as before. Runs already started keep their runner.

#### Machine kinds by trust class

`runners.machine_kind_denials` (super admin, `PUT /api/v1/runners/settings`, API only) lists pairs of a trust class and a machine kind (`container`, `linux_vm`, `macos_vm`) that a new local run on a registered runner may not use.

- The list only denies. It never admits what a built-in rule refuses.
- Writing site config on a rolled-back release that does not know the list clears it. Set it again after upgrading again.
- It is judged for a new run at create, at the queue's start and at dispatch, never at revive.
- A pool places the run on a class that admits it. Denied everywhere, the answer is `placement_denied`.
- With a list set, a runner of no known trust class takes no new run.
- An entry with a `site_id` holds only on runners whose pool is at that [site](sites.md), and only while sites are on; its refusal names the site. Elsewhere it counts as not listed.
- A macOS VM needs `managed_device` whatever the list says.
- The list covers local runs on registered runners only. The server's Docker, which runs containers only, is not judged.

The switch is only as strong as the mark: review marked runners against your MDM inventory, and unmark (`wardyn runner trust <runner-id> personal --reason "<why>"`) a laptop that leaves management.

### bedrock_sso on a laptop runner

- A `bedrock_sso` model provider works on your own runner with AWS SSO proxy-inject on (`WARDYN_AWS_SSO_PROXY_INJECT`, the default).
- On a lane the proxy does not re-sign, the sandbox gets a placeholder `~/.aws`; the proxy injects your own AWS session at the run's `portal.sso` host, relayed to your runner as your own credential.
- Only a `credential_source: per_user` session qualifies. A shared AWS session is refused (`placement_credential`).
- With proxy-inject off the sandbox would hold your real SSO token cache. A local `bedrock_sso` run is then refused at Review, preflight and create (`placement_credential`, naming `SandboxSpec.SecretEnv[WARDYN_AWS_SSO_CONFIG_B64]`), before Launch.
- With proxy-inject on, `WARDYN_AWS_SSO_CONFIG_B64` is plain container env. `docker inspect` and a k8s pod spec show the SSO start URL, region, account id and role name, but no token or client secret.
- On that lane the short-lived role credentials the SDK mints from it are still resident in the sandbox, because SigV4 signs in-process. A lane is not re-signed with `WARDYN_AWS_SIGV4_AT_PROXY` off, with `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE` set, or with one AWS host the proxy cannot sign for.
- With `WARDYN_AWS_SIGV4_AT_PROXY` on (on by default) and every AWS host of the lane one the proxy can sign for, the run's proxy on your runner re-signs instead. The sandbox then holds a placeholder key pair and has no route to the `portal.sso` host ([ENV.md](../ENV.md#wardyn_aws_sigv4_at_proxy)).
- Role credentials the proxy has already redeemed keep signing until whichever comes first:
  - 5 minutes before they expire, at most the permission set's session duration (set it to `PT1H`);
  - about 1h5m after the runner loses its link.
- Ending or killing the run, or revoking the runner, stops the proxy at once while the runner is connected.
- The provider's sign-in and renewal: [AWS SSO per person](../OPERATIONS.md#aws-sso-per-person).

### Private endpoints and `internal_hosts`

- The organisation's [`internal_hosts`](../OPERATIONS.md#network-upstream-proxy-and-egress-redirects) declarations reach a laptop runner's proxy as a cluster's. A host that resolves to a private address (PrivateLink, a zero-trust client's `100.64.0.0/10` range) is reached when declared there. Its decision row reads `rule_source: site-config:internal-host`; one an egress approval released reads `approval:<id>`.
- A declaration lifts only the private-IP guard for that suffix. The egress allowlist still decides, and loopback, link-local and metadata addresses stay closed.
- On a laptop the sandbox resolves through the person's network, so declare `cidrs` on each entry a laptop estate uses. An entry without them lifts the whole private range for that suffix.
- The organisation's upstream proxy, trusted CA, `upstream_proxy_no_proxy` and LLM upstream overrides are still not sent to a laptop's proxy, except a flagged provider's gateway address ([a model gateway on a laptop runner](#a-model-gateway-on-a-laptop-runner)). The runner's own CA bundle takes the trusted CA's place: see below.
- A key or `custom_endpoint` provider with a base URL (a gateway) needs those overrides, so its harness is refused on your own runner (`placement_credential`), naming the vendor hosts and a remote-hosted runner. The exception is a provider an administrator set `allow_person_credential_on_laptop_runners` on, on a managed device.

### A corporate CA on a laptop runner

- Behind a TLS-inspecting proxy, give the runner your organisation's roots. Every run's proxy and sandbox then trust them beside the system roots and the run's own interception CA.
- Certificates only, your organisation's roots, 64 KiB at most: a merged system bundle is refused.
- Only `--trusted-ca-file` or `WARDYN_TRUSTED_CA_FILE` (what setup writes) is read, never `SSL_CERT_FILE` or `SSL_CERT_DIR`.
- When an organisation's own CA is also staged and the two pass 64 KiB, agent images older than 0.9.3 trust only the organisation's roots.

The bundle is read when `serve` starts; a bad file stops it and is named.

1. Export the roots. On macOS (one `-c` per root):

   ```sh
   security find-certificate -a -p -c "Example Corp Root CA" /Library/Keychains/System.keychain \
     > "$HOME/Library/Application Support/wardyn/corp-ca.pem"
   ```

   On Linux:

   ```sh
   mkdir -p ~/.config/wardyn
   cat /usr/local/share/ca-certificates/*.crt > ~/.config/wardyn/corp-ca.pem      # Debian, Ubuntu
   cat /etc/pki/ca-trust/source/anchors/*.pem > ~/.config/wardyn/corp-ca.pem      # Fedora, RHEL
   ```

2. Run setup with the file. It checks the file before the token is spent; a rerun keeps it. If the kept file has moved, rerun with `--trusted-ca-file <new file>`.

   ```sh
   wardyn-runnerd setup --org https://wardyn.example --trusted-ca-file ~/.config/wardyn/corp-ca.pem
   ```

3. If your shell's `SSL_CERT_FILE` already names the roots, setup says so; pass it with `--trusted-ca-file "$SSL_CERT_FILE"`.

### Session recordings

**Recording defaults to `preferred`: a runner that does not record (started with `--recording-store off`, or older than 0.9.3) still takes runs, and they run unrecorded.** To refuse those runs instead, an admin sets `"recording": "required"` on the organisation's defaults (`PUT /api/v1/runner-pool-defaults`) or on a pool (`PUT /api/v1/runner-pools/{id}`). Read the organisation's defaults first: that `PUT` replaces the whole document, so a write that leaves `pool_id` or `barrier` out clears it (leaving `recording` out keeps it).

- `wardyn-rec` uploads a laptop run's cast to `wardyn-proxy:3128`, as on a cluster. The proxy's in-cluster control-plane name maps to the runner's relay by design, which carries the upload to the organisation bound to the run's own runner.
- The organisation decides per run, at dispatch. With its recording store off (`WARDYN_RECORDING_STORE=off`) the run page says `org_off`.
- `wardyn-runnerd serve --recording-store off` is the runner's ceiling: it never records a run's terminal session. Otherwise the runner records the runs its organisation asks it to; a runner older than 0.9.3 records by its own setting, and counts as not recording.
- The organisation, not the runner, records console and SSH sessions opened through it, and terminals attached on the laptop itself (`WARDYN_ATTACH_LOCAL`), even on a run marked not recorded, while it has a recording store.
- Under `required`, a run only a non-recording runner could take is refused `runner_recording_off`, and with the store off every run is refused `recording_store_off`, as is saving `required`. A defaults write that leaves `recording` out keeps it.
- Under `preferred` the page says `runner_declined`. A cast from a recording runner older than 0.9.3 clears it; any other runner's upload is refused `409` `recording_off`.
- An upload with no store is answered `409` `recording_off`, a reason the `brokered:recording` row and `wardyn-rec`'s log carry (migration `0180_run_recording`).

### A model gateway on a laptop runner

- A run on your own runner may use a gateway provider when an administrator sets `allow_person_credential_on_laptop_runners: true` on it and a security admin has marked the runner as a managed device.
- The provider must use your own credential (your key, or your sign-in to the gateway), not one the organisation holds for a service. It must not send the run identity (`gateway_identity`).
- The runner is sent that provider's gateway address and its extra headers, and nothing else of the organisation's network.
- Your computer must reach the gateway: on the corporate network or VPN, through the runner's own upstream proxy if it has one.
- The gateway's certificate must chain to the system roots or to the runner's `--trusted-ca-file` bundle: the organisation's own roots are not sent to the runner.
- A gateway on a private address must be in `internal_hosts` (see [Private endpoints and `internal_hosts`](#private-endpoints-and-internal_hosts)).
- A runner that is not marked as a managed device, and every other gateway, are refused as before.

### A corporate upstream proxy on a laptop runner

- Where the only way out is your organisation's HTTP proxy, give the runner its URL. Every run's proxy then chains its egress through it.
- The organisation's own upstream proxy is not sent to a laptop; this is the laptop's own.
- Start `serve` with `--upstream-proxy http://proxy.example:3128` or `WARDYN_UPSTREAM_PROXY`. Only `http://` is supported. The URL is checked at startup, never sent to the organisation, and never printed.
- Setup does not write it. Add it to the service's environment after setup (the env file on Linux, mode `0600`), and again after a rerun, which rewrites that file.
- Put a credential in the variable, not the flag: a flag shows in the process list.
- Its own organisation connection needs `HTTPS_PROXY`: [a runner behind a corporate proxy](../runner-registration.md#a-runner-behind-a-corporate-proxy).
- On macOS do not put a credential in the LaunchAgent: the plist is mode `0644`, readable by every local account. Use a proxy URL without one, or run with `--no-service` and a `0600` environment file that holds `WARDYN_UPSTREAM_PROXY`. See [`WARDYN_UPSTREAM_PROXY`](../ENV.md#wardyn_upstream_proxy).

### Running without a service

- `wardyn-runnerd setup --no-service` registers, installs the binary and writes `runnerd.json`, then prints the command that runs the runner. It installs no systemd unit or LaunchAgent and runs no service command.
- Use it where you run the runner yourself, or device management installs the unit.
- It is refused while a systemd unit or LaunchAgent for this runner is installed: running both would be two processes with one identity, which the organisation refuses. Remove the service first (`systemctl --user disable --now wardyn-runnerd` or `launchctl bootout`, then delete its file), then run setup again.
- The settings file is `runnerd.json` in `<user configuration directory>/wardyn`, mode `0600`: see [the runner's settings file](../runner-registration.md#the-runners-settings-file).

1. Run `wardyn-runnerd setup --org https://wardyn.example --token-file <file> --no-service`.
2. Run the printed command from a shell that stays open: `'<binary>' serve --config '<path>'`. Setup prints it with the quoting your shell needs; on macOS the paths hold a space (`Application Support`), so copy the printed line rather than retyping it.
3. Claim the runner as for a service: see below.

### How audit decisions reach the organisation

- A run's proxy sends each egress decision to `wardyn-runnerd`, which alone writes it to the run's spool, `spools/<run>` in its state directory. It sends the spool to the organisation and deletes each record the organisation acknowledges.
- The proxy shares no directory with the runner, so an engine in a VM (Docker Desktop, Colima, Rancher Desktop) records decisions as a native one does.
- The proxy dials `host.docker.internal`, which its hosts map to the relay's address, at the port `wardyn-runnerd` keeps in `decision-sink.addr`. The connection is pinned to `decision-sink.key`, and each proxy has its own key: one run's proxy cannot write another run's decisions.
- A request whose decision cannot be recorded is not sent. A decision a stopped proxy never delivered is counted, and the organisation gets a `builtin:spool-lost` deny carrying the count. On Docker, a cleanup that reads no proxy key can detach a serving replacement and count its credit as lost ([#4656](https://github.com/cjohnstoniv/wardyn/issues/4656)).
- After a restart `wardyn-runnerd` listens on the same port before it stops the runs' proxies, so a proxy still running delivers what it holds first.
- The runner and organisation share one wire protocol version, and the organisation uses a newer runner feature only when the runner advertised it in its caps. An older runner keeps working with fewer features.
  - A newer runner is not promised to work against an older organisation, which is why the organisation goes first. See [Runner and organisation versions](../runner-registration.md#runner-and-organisation-versions).
  - Clear the runner's state directory before rolling a runner that ran anything under 0.9.3 back to 0.9.2.
- Upgrade the organisation before its runners. A runner newer than 0.9.3-rc.2 configures its proxy with `decision_sink`, which a proxy image from 0.9.3-rc.2 or older does not know. An unpinned runner of an older organisation takes that image (below), so its runs fail to start; a pinned runner needs an image at least as new as its own release.

### The proxy image a laptop runner uses

- An unpinned runner follows the organisation: at every connect it takes the proxy image the organisation answers for its architecture, so an upgraded organisation's image reaches the laptop without a reinstall. Runs started from then on use it; runs already going keep theirs.
- It takes any well-formed image the organisation names, including an older one. There is no version floor, and the change is logged at info level only.
- A proxy older than the organisation refuses a configuration that carries a field it does not know, because the proxy reads its configuration strictly. The run then fails to start rather than running with a rule dropped, so pin only an image from the organisation's own release.
- To fix the image, run `wardyn-runnerd setup --proxy-image <image>`. Setup marks it pinned and `serve` then never replaces it. A mirror of your own that is not the registration image, and an image `serve` is given by flag, count as pinned too.

### Sharing a folder: the settings

<a id="drive-roots-on-a-laptop-runner"></a>

A shared folder has to pass every setting below.

| Setting | Where | Who sets it | macOS VM only |
|---|---|---|---|
| Workspace roots, and writable roots for a writable share | The organisation's server: `WARDYN_USER_WORKSPACE_ROOTS` (or a member's entry in `WARDYN_USER_WORKSPACE_ROOTS_MAP`), `WARDYN_USER_WRITABLE_ROOTS` | The server's operator | |
| Drive roots | The runner: `wardyn-runnerd setup --drive-root <dir>`, or `DriveRoot` in a managed profile | The machine's person, or the MDM | |
| Full Disk Access for the guest agent | The base image, once, in `edit-base` ([Editing a base](macos-vm-base-image.md#editing-a-base)) | Whoever edits the base | yes |

What you see tells you which one is missing:

| What you see | Missing | Fix |
|---|---|---|
| "is outside every member workspace root", or "configures no member workspace roots" | Workspace roots | The operator sets `WARDYN_USER_WORKSPACE_ROOTS` (and `_MAP`), and `WARDYN_USER_WRITABLE_ROOTS` for a writable share |
| "is attached to a workspace whose owner's member workspace roots no longer hold it", or "none of that person's member workspace roots" | The workspace owner's workspace roots | Remove the folder from that workspace, or the operator sets that person's roots to cover it again (`WARDYN_USER_WORKSPACE_ROOTS` or `_MAP`); an operator sees which workspace in the audit log |
| "which shares no folders", "is outside every --drive-root its runner shares", or "this runner shares no folder" | Drive roots | `wardyn-runnerd setup --drive-root <dir>`, or `DriveRoot` |
| A macOS run stops within 10 seconds with "approve Full Disk Access for the Wardyn guest agent in edit-base" | Full Disk Access | Grant it to the guest agent in `edit-base` |

Drive roots:

- A drive bound to a person's own runner mounts only below a **drive root** the runner advertises, and a folder bound to it only inside one, or the root itself. With none, the organisation refuses drives and bound folders on it.
- The person gives the installed service its roots when they set it up: `wardyn-runnerd setup --drive-root /Volumes/team-share --drive-root /srv/x`. Setup writes them to `runnerd.json` as `drive_root`; a rerun with `--drive-root` replaces the list, and a rerun without it keeps it. The roots are not in the unit or the LaunchAgent.
- A managed Mac can set them in the profile instead (`DriveRoot`, an array of strings), which outranks `WARDYN_DRIVE_ROOT` and `runnerd.json`; a `--drive-root` on `serve` outranks all three.
- Each is an absolute, cleaned folder below `/`. A bad value refuses `serve` and `setup`, naming where it came from. `wardyn-runnerd doctor` prints the roots in effect and their source.
- Docker runners only: a Kubernetes or folders runner refuses a drive root from any of these sources.

### The Docker engine setup and serve use

- `wardyn-runnerd` reads `DOCKER_HOST` and the engine's default socket.
- Setup refuses `DOCKER_CERT_PATH`, `DOCKER_TLS_VERIFY` and `DOCKER_API_VERSION`: the service never sees them, so it would reach a different engine than the one setup checked.
- A selected docker context (`docker context use`, `DOCKER_CONTEXT`) is resolved when it is a local unix socket, and carried into the service as `DOCKER_HOST`. A TCP, SSH or TLS context is refused with the `DOCKER_HOST` to set instead.

## Claiming a runner

1. The owner mints a single-use `wdr_` registration token (`wardyn runner setup`). It lasts 1 hour, and needs the [`self_host_runner`](capabilities.md#self_host_runner) permission; admins are never asked.
2. An admin can mint one for a named person (`--owner`). It lasts 72 hours so MDM can deliver it, and needs no grant.
3. On the laptop, `wardyn-runnerd setup --org <url> --token-file <file>` generates an Ed25519 key pair locally, installs the service and prints the key fingerprint.
4. The org records an `unclaimed` runner. It is offered no run and relays nothing, and it expires after 24 hours.
5. The owner, signed in as themselves, claims it in *Settings → My runner*, or locally with `WARDYN_TOKEN=<own API token> wardyn runner claim --pool NAME --default`. `wardyn runner setup` does every step.
6. The runner is now `claimed` and takes runs owned by its owner, once it is in one of the owner's pools (`placement_unavailable` otherwise).

- An admin can mint a token for a person but can never complete the claim.
- A stolen token shows up in *My runner* as a runner the owner did not register.
- Without the `self_host_runner` permission, `POST /api/v1/me/runners/tokens` answers `403` `capability_feature` (target `me.runners.tokens`). Existing runners and claims keep working.
- Commands, MDM flow and the claim refusal causes: [Set up a runner](../runner-registration.md#set-up-a-runner).

## Installing with a macOS package and MDM

- Every release from 0.9.3 carries `wardyn-runnerd.pkg`, a universal (Apple silicon and Intel) installer for `wardyn-runnerd` (from 0.10.0 also the `wardyn` CLI), and a managed-preferences profile template, `deploy/runner/macos/wardyn-runnerd.mobileconfig` (also inside the package and `wardyn-runner-units.tar.gz`).
- The package installs both binaries and a LaunchAgent. It is for managed Macs, listed under *Other ways to install* ([ranked install paths](../runner-registration.md#install-the-cli)); a person installs the CLI with `install-cli.sh`. It cannot register the laptop: that needs a person's single-use token ([Claiming a runner](#claiming-a-runner)).
- **Current release packages are signed with a Developer ID and notarized; some earlier ones are unsigned.** A package built without the signing secrets is unsigned too, and Gatekeeper refuses a double-click on it.
  - For an unsigned build on macOS 15 and later, open **System Settings**, then **Privacy & Security**, and choose **Open Anyway** (right-click, **Open** no longer works there).
  - Apple's native MDM app install needs a Developer ID Installer signature, which a release package has. For an unsigned build, push the package from an MDM agent or script (a Jamf or Kandji policy, or `installer -pkg` run as root).

| Installed path | What it is |
|---|---|
| `/usr/local/wardyn/bin/wardyn-runnerd` | the runner (linked to `/usr/local/bin/wardyn-runnerd`) |
| `/usr/local/wardyn/bin/wardyn` | the CLI (linked to `/usr/local/bin/wardyn`) |
| `/Library/LaunchAgents/com.wardyn.runnerd.managed.plist` | starts the runner at login, like the agent `setup` writes |
| `/usr/local/wardyn/bin/runnerd-managed-start` | the agent's launcher: idle until the person is registered |
| `/usr/local/wardyn/share/wardyn-runnerd.mobileconfig` | the profile template |
| `/usr/local/wardyn/bin/wardyn-macvm` | the macOS VM helper (it runs on Apple silicon only). An Apple silicon install runs it once to set up the shared ledger; it is otherwise unused unless [macOS VMs](macos-vms.md) are turned on |
| `/Users/Shared/Wardyn/` | the shared macOS VM ledger, root-owned: Apple silicon installs make it at install time, Intel installs have none (that is not damage). See [The shared ledger](macos-vms.md#the-shared-ledger) |

1. Fill in the profile template (`OrgURL`, two fresh UUIDs, your organisation name) and push it from your MDM as a **custom settings** profile.
2. Push `wardyn-runnerd.pkg` with the same MDM, as a policy or script that runs `installer -pkg wardyn-runnerd.pkg -target /` as root (see above).
3. Deliver each person's registration token to a file only they can read ([Claiming a runner](#claiming-a-runner), step 2).
4. As that person, run `wardyn-runnerd register --org <url> --token-file <file>`, then `launchctl kickstart gui/$(id -u)/com.wardyn.runnerd.managed` (or log out and in).
5. The person claims the runner as usual, then runs `wardyn login <url>` once (`setup` does that itself).

- **The package receipt (`pkgutil --pkg-info com.wardyn.runnerd.pkg`) records `X.Y.Z` for candidates and the final release alike.** For fleet inventory, collect `/usr/local/wardyn/bin/wardyn-runnerd --version`, which keeps `-rc.N`: a CLI install can replace `/usr/local/bin/wardyn`.
- **An upgrade restarts the runner only for the person at the console.** Anyone else logged in (fast user switching) keeps running the old one until they log out and in, or run `launchctl kickstart -k gui/$(id -u)/com.wardyn.runnerd.managed` themselves.
- **Without MDM** install the package, then run [`wardyn runner setup`](../runner-registration.md#wardyn-runner-setup), or `wardyn-runnerd setup --token-file <file>` (`--org <url>` without a profile).
  - `setup` stops the managed agent, writes the agent `com.wardyn.runnerd` in the person's own `~/Library/LaunchAgents`, and the managed agent stays idle. `serve` also takes a lock in the runner state directory, so a second `serve` for one identity exits with a message.
- Logs go to `~/Library/Logs/wardyn/runnerd.log` either way; `serve --log-file` rotates it at 10 MiB, keeping `.1` to `.3`. A crash goes to `runnerd.crash.log` beside it. `serve` moves a crash log over 1 MiB to `runnerd.crash.log.1` when it starts, so the log is bounded at each start, not held to a hard cap.

### Managed preferences

- The profile's preference domain is `com.wardyn.runnerd`, which macOS writes to `/Library/Managed Preferences/com.wardyn.runnerd.plist`. A user-scoped profile lands in `/Library/Managed Preferences/<user>/com.wardyn.runnerd.plist` and wins over the device-wide file for that user.
- `wardyn-runnerd serve` reads it as the default of a flag. A flag wins over the profile, and the profile wins over the environment variable `setup` writes, unless the profile sets `lock_security_settings` (below). An empty key is unset.

| Key | Same as | Notes |
|---|---|---|
| `OrgURL` | `--org` | required for `serve` unless `--org` is passed; also the default of `setup --org` |
| `ProxyImage` | `--proxy-image` | an image pin; left out, the image the organisation named at registration, else the release image matching the binary |
| `RelayListen` | `--relay-listen` | left out, found by a probe container |
| `RelayHostTarget` | `--relay-host-target` | left out, found by a probe container |
| `InternalNetwork` | `--internal-network` | default `wardyn-internal` |
| `TrustedCAFile` | `--trusted-ca-file` | a PEM bundle path; deliver the file with a package or script your MDM runs ([A corporate CA](#a-corporate-ca-on-a-laptop-runner)) |
| `OrgCAFile` | `--org-ca-file` | a PEM file of extra roots for the runner's own connection to the organisation only; root-owned, not writable by group or others |
| `RecordingStore` | `--recording-store` | `pg`, `fs` or `off` |
| `DriveRoot` | `--drive-root` | an array of strings: the folders drives and bound folders may mount from ([Drive roots](#drive-roots-on-a-laptop-runner)); left out, none |
| `DockerHost` | `DOCKER_HOST` | the engine's socket, when it is not the default |
| `ArtifactBase` | `wardyn runner install --artifact-base` | read by the `wardyn` CLI, not `serve`: the release mirror for `wardyn runner install`, `upgrade` and `setup`, ahead of the one saved in `cli.json` |
| `MacOSVM` | `WARDYN_RUNNER_MACOS_VM` | a boolean, off by default: offers [macOS VM sandboxes](macos-vms.md) from this Mac. The organisation's `WARDYN_MACOS_VMS` must be on as well |
| `MacOSVMImageURL`, `MacOSVMImageHash` | `macos-vm prepare --ipsw-url`, `--sha256` | an https mirror of Apple's restore image and the SHA-256 its image must have; prepare never falls back to Apple |
| `MDMManaged` | none: profile only | a boolean: this Mac is managed. The runner reports it with the posture file's evidence (`mdm_file`), only when the posture file below is absent |
| `DiskEncrypted` | none: profile only | a boolean: the disk is encrypted, read with `MDMManaged`; left out, the runner's own probe answers |
| `MaxRuns`, `TotalCPU`, `TotalMemoryGB`, `PerRunCPU`, `PerRunMemoryGB` | `--max-runs`, `--total-cpu`, `--total-memory`, `--per-run-cpu`, `--per-run-memory` | defaults for `register` and `setup` limits (a flag wins); `PerRunCPU` and `PerRunMemoryGB` also size `macos-vm prepare` when the organisation has sent no per-run limit |
| `lock_security_settings` | none: profile only | a boolean, off by default; `true` locks the six security keys below |

- With the lock on, `OrgURL`, `ProxyImage`, `TrustedCAFile`, `OrgCAFile`, `RecordingStore` and `DriveRoot` in the profile win over a flag, and `serve` and `setup` refuse a flag or environment variable that disagrees, naming `lock_security_settings`.
- A value other than true, false, 1 or 0, or a profile that cannot be read, refuses start. Only a macOS profile can set it: there is no flag, variable or file twin.
- A key the profile leaves empty, and every other key, keeps the order above.

### macOS VM sandboxes on a managed Mac

- A Mac can run macOS VM sandboxes (`machine_kind: macos_vm`) when both its switch and the organisation's are on. [macOS VM sandboxes](macos-vms.md) has the requirements, the base image and the limits.
- The Mac must be company-managed in the two ways the page names: a security operator marks it `managed_device`, and your MDM delivers the posture file.

1. Push the package as above. The VM helper runs on Apple silicon only, and macOS VMs need macOS 26 or later. On macOS 26 the first prepare needs [setup by hand](macos-vms.md#setup-by-hand) once.
2. Add the `MacOSVM` key to the profile, set to `true`.
3. Set `MDMManaged` and `DiskEncrypted` in the profile, or push the posture file with a script (the file wins when both exist). The file goes to `/Library/Application Support/Wardyn/posture.json`, owned by root, writable by root only and at most 4 KiB, and holds these two keys and no other; an unknown key makes the runner ignore the file:

   ```json
   {"mdm_managed": true, "disk_encrypted": true}
   ```

   Set `disk_encrypted` to the Mac's real FileVault state. The file decides both, and a key left out reads false.
4. Have a security operator run `wardyn runner trust <runner-id> managed_device --reason "<why>"`.
5. Ask the Mac's person to run `wardyn-runnerd macos-vm prepare` in Terminal on the Mac (it uses the runner's saved per-run limits) while on power, with Docker running.

- The Mac offers macOS VMs only while someone is logged in. With FileVault on, that is after a login following each restart.
- macOS VMs need a pool where every runner offers them; a mixed pool refuses them. This matches Linux VMs.

## A folder on your computer for a remote sandbox

A run on another machine can take a folder from your computer. Your runner serves it in a folder-only mode: one
install, outbound only.

1. An admin sets `WARDYN_COMPUTER_FOLDERS=true` ([ENV.md](../ENV.md#wardyn_computer_folders)). It is off by default.
2. On your computer, claim a runner as in [Claiming a runner](#claiming-a-runner), then serve it in folder-only mode:

   ```sh
   wardyn-runnerd serve --substrate folders
   ```

   It needs no Docker, and lists your home folder unless `--folder-root <dir>` (repeatable) narrows it.

   It never sends a hidden folder (its name starts with a dot), a folder inside one, or the `Library` of a Mac home folder, because programs start from there. Hidden folders inside the folder you choose, such as `.github`, still go with it.

   To share a folder inside a hidden one, name the hidden folder with `--folder-root`. That shares every folder in it: `~/.config` also shares `~/.config/autostart`, where a run could add a program that starts when you sign in.

   At start it opens every folder from the top of the drive down to each root: if your user cannot read one, it refuses to start and names that folder.
   Also set `"substrate": "folders"` in `runnerd.json` ([the settings file](../runner-registration.md#the-runners-settings-file)), so `wardyn-runnerd doctor` reads the same substrate as `serve`. Setup does not write it.
3. In New Run, add "Your computer" under Files, pick the folder, and choose **Both ways** or **Copy in only**.

What happens:

- Wardyn copies the folder in, and holds the agent until that copy lands. A
  failed copy fails the run, naming the folder. The run detail shows the first copy's files, bytes and refused paths.
- One side edits at a time: the sandbox, while the run is live. With **Both ways**, its changes come back when the run
  ends, before the sandbox is stopped, except as below. Nothing on your computer is deleted. With **Copy in only**,
  nothing comes back.
- A file changed on both sides keeps your computer's copy, and the sandbox's is saved beside it as
  `<name> (sandbox conflict <run>)<ext>`. If it can't be saved, neither side changes and the file is listed as not
  brought back. A later run copies these in like any file; a `.wardynignore` line `* (sandbox conflict *)*` leaves
  them out.
- On filesystems that cannot sync a directory, and for read-only files on Windows, a power loss can drop a
  just-written change; Wardyn logs a warning and continues.
- Before a pass back, Wardyn stops the agent and cuts its egress. A krun run is refused at start.
- A stop that keeps the sandbox, such as a lease end, an out-of-memory kill or a daemon restart, keeps its files for
  [`WARDYN_ENDED_RUN_GRACE`](../ENV.md#wardyn_ended_run_grace). When the run is finally stopped, a task sandbox on the
  server's Docker is started again with no network and nothing running but its idle process, for the pass back, and
  is then stopped.
- An interactive run's sandbox, a sandbox on a runner and a virtual machine are not started again: no pass runs, and
  the run says its changes were not brought back.
- Known limit: on a virtual machine sandbox, the agent can stay running with its network for up to about 2 minutes
  after the run ends, while the first pass back runs (its timeout).
- On a Kubernetes runner, or a runner older than 0.10.0, Wardyn stops the sandbox's proxy before the first pass back
  instead. The agent has no network, but it is left running and can still change files while the pass runs. If the
  proxy can't be stopped, no pass runs.
- On Kubernetes in server mode, no pass back runs while the agent is still running: the sandbox is stopped and the
  run records that its changes were not brought back. A pass back runs only after the agent has exited.
- On Kubernetes, a pass back after the agent has exited reads the folder from the sandbox's main container. That
  container sees the folder only on a volume it shares with the agent, such as the work folder (`/home/agent/work`)
  of a run with a disk size (`disk_mib`), or a drive. Anywhere else no pass runs, and the run records why.
  - The same holds where the two containers have different volumes mounted at or below the folder.
- A Kubernetes runner older than 0.11.0 sends that pass to the agent's ended container, where it does not start.
- On Kubernetes the first copy in, before the agent starts, has the same rule: a folder on none of those volumes fails
  its first sync, and the agent is not started. That holds whatever the run's `data_out` rule or `deny_pull`. A
  Kubernetes runner older than 0.11.0 still copies it where the agent never sees it.
- `wardyn folder bring-back <run>` ends a **Both ways** run early: the agent is stopped, then its changes come
  back. Only you can do it.

> [!WARNING]
> **When folder changes are lost.**
>
> - A kill is containment: it ends the run without bringing the folder back. To keep the sandbox's changes, run `wardyn folder bring-back <run>` before you end the run; the console has no Bring back control yet.
> - If the agent can't be stopped, no pass runs, the run still ends and the sandbox's changes are discarded. The folder on your computer is not touched.
> - If the sandbox's proxy can't be stopped, the sandbox is stopped and its folder changes are not brought back.

- A run stopped for being idle or for its maximum age brings its changes back the same way, so the stop can take up to 2 more minutes while they come back.
- A run kept after its end is torn down on the first pass that can take its lock, and brings its changes back the same way. If that lock is held 5 minutes after the end was due, the sandbox is stopped without its changes: about 6 to 7 minutes after, on a sweep running on time.
- A runner on a different Wardyn release can refuse a bring-back until it is upgraded.
- A forced stop of an ended run, when its lock is held 5 minutes past the end, normally stops the sandbox. Changes not yet copied back are lost and recorded "not brought back". A runner, a virtual machine and Kubernetes in server mode stop it the same way.
- The exception is a Docker sandbox hosted on the server. If its folder record could not be read, or its copy back may still be in flight, it is kept with its network proxy stopped. "Not brought back" may then not be recorded.
- A failed forced stop is retried on the next watcher tick, normally within a minute.
  - Each retry is held to 60 seconds, but some steps keep their own budgets.
  - Those are a Docker stop (60 seconds), the end's own teardown (90 seconds for a macOS VM run), the folder record write and each settle write (15 seconds).
  - So one retry can run past 60 seconds by those budgets, and is still bounded.
  - Runs whose stop is not confirmed are retried one after another, so several stuck runs make the tick longer.
- A copy back that finds the folder busy keeps a sandbox that can be held until the pass finishes. A virtual machine, or an agent that cannot be stopped alone, is stopped at that visit and recorded "not brought back"; the same holds for such a sandbox whose last pass may still be running.
- Update the server first, then every laptop runner: a runner from this release answers busy, and an older server reads that as an error and stops the sandbox.
- Update the Wardyn runner on every laptop: most folder sync fixes in this release run in the runner, so a laptop with an older runner keeps the older folder sync behaviour.
- An older runner keeps working. If one of its passes back goes unanswered, the next is sent an hour or more later, on the hourly sweep. That pass can still run beside a stuck one, which only an updated runner prevents. A run started before the server was updated waits the same way for its first pass back.
- Meanwhile a sandbox on the server's Docker is kept with its agent stopped and no network. One on a runner or on Kubernetes is kept with its agent stopped; its network is not cut. A virtual machine's sandbox cannot be kept that way: its pass is sent at once, as before, and can still run beside a stuck one.
- Changes still not brought back after two passes in a row that bring nothing back are lost, with a failure record.
- The copy follows the `wardyn sync` rules: `.git` stays on your computer, `.gitignore` and `.wardynignore` apply,
  symlinks are refused, and `WARDYN_SYNC_DENY` applies to every pass.
- The runner checks every path itself:
  - It lists only folders under its roots, and never sends a root whole: open it and choose a folder inside.
  - It never sends a home folder or a folder above one, a hidden folder, or the `Library` of a Mac home folder.
  - It follows no symlink.
  - It refuses a credential folder. Each pass, both ways, leaves out every one inside yours, at any depth and
    letter case: `.ssh`, `.aws`, `.azure`, `.claude`, `.wardyn`, `.gnupg`, `.docker`,
    `.kube`, `.config/gh`, `.config/gcloud`, `.netrc`, `.git-credentials`, `.git/config`, `Library/Keychains` and `macos-vm.noindex`, the macOS VM directory.
    A project's own `.claude` or `.docker` folder is left out too.
  - While you browse, only folder names, file counts and sizes reach Wardyn.
- A Linux VM sandbox gets the folder the same way, into its guest as `agent`.
- The runner opens no port, Wardyn never connects in, and the runner never reaches into a sandbox: Wardyn joins the
  runner's own outbound session to the sandbox's `sftp-server`.

Not yet: live sync, and **Pause sync**.
For now this needs a single-replica deployment: with several replicas, a runner connected to another replica reads as
offline.

### Organisation walls for folders

An organisation can wall off folders from a person's computer with the policy knob
[`local_folders`](../POLICIES.md#local_folders), set on the boundary, a unit or a run's policy. It covers `wardyn sync`
folders and the folders above.

- `deny_remote` refuses a folder from your computer for a run on another machine. A `wardyn sync` folder needs
  `--placement local` and a run on your own runner.
- `deny_pull` keeps the sandbox's changes from coming back: **Both ways** is refused at create, the pass back and
  `wardyn folder bring-back` are refused, and `wardyn sync --pull` stops before it connects.
- `max_push_mib` and `max_pull_mib` cap one sync session or one pass. The size limits count per session: a new session
  or pass starts again at zero.
- `deny` adds ignore patterns to `WARDYN_SYNC_DENY`. `wardyn sync` and the runner skip a matching path.
- Each refusal names the layer that set its wall. The run detail shows when a pass back is walled off, and why.
- The walls are kept on the run when it starts; a change reaches runs started after it.
- Set `local_folders` walls only once every control-plane replica runs this release.

## A workspace folder on your runner

A workspace folder can live on your computer: the `local_dir` source names your runner, and its runs run only there.

1. Give the runner a [drive root](#drive-roots-on-a-laptop-runner) that covers the folder.
2. Add the folder with **On my runner**, or `wardyn workspace create --runner <runner-id> --add dir:<path>`.
3. Run it in a pool that holds that runner, with placement local.

- Wardyn checks only the path's text; it never scans the folder.
- The runner resolves links and checks the real path against your roots and its drive roots. A writable folder must also sit in the writable roots.
- An older runner, without `bound_folders` in its caps, is refused the run until updated.
- If the runner is revoked or removed, or the workspace changes owner, runs are refused (`workspace_source_runner_unavailable`); add a new workspace.
- Record and verify refuse such a folder. The workspace scan and env-as-code skip it, and a scan of the source itself is refused (`source_scan_runner_bound`).
- A policy mount of the folder, on a run that attaches the workspace, and a `write:` requirement on the folder or on a path inside it are checked by their text too.

## Offline and revocation

| Situation | Behaviour |
| --- | --- |
| Link down at run creation | Refused `runner_offline`; no run row exists |
| Link down at a Linux VM sandbox's creation | Refused `runner_offline`; the VM does not start |
| Link drops mid-run | Nothing is torn down; the proxy enforces its cached policy and spools decisions. A full spool holds a request up to 5 s, then answers a retryable `503` naming the runner's link |
| A Linux VM sandbox's audit spool fills | The runner ends the VM, powered down and kept. A container keeps the hold and `503` above |
| Link down past the lapse (about 1h5m) | The runner stops the proxy itself and keeps the agent and files |
| The runner process restarts | Each run keeps its network until the lapse time saved from its last lease, at most 65 minutes after the restart; a fresh lease continues it. A run past that time, or failed or half-created, is cut off until revived. |
| The control plane restarts, or answers `503` while it starts | The runner reconnects once the organisation answers; live runs keep running. A teardown of a run it keeps only for containment is refused, so it cannot hold the connection; the next restart kills that agent instead. Nothing needs resetting |
| The computer is registered again under a new identity | At first start `serve` stops the old registration's run proxies, then moves `offline/`, `spools/` and `output/` into `previous/` (Docker; spooled decisions are kept, not delivered). If one cannot be stopped, it exits naming the fix and retries next start |
| Revoked by the owner or a security operator | The org ends that runner's unfinished runs `KILLED` and runs the kill cascade; the runner stops every governed proxy |

A restarted runner may use another relay address. It then reports the relay unreachable and names the runs to revive.

On a runner older than 0.9.3, a run kept only for containment could loop on refusals until the runner forgot it. Keeping `spools/` and `offline/` was not enough there: deleting the state was the only recovery, at the cost of undelivered audit records.

"Offline" and "ungoverned" are never the same thing: an offline runner is still governed and runs nothing new.

- Switching runners off, and revoking a runner, close the live session on the replica that served the request.
- A revoked runner's session on another replica closes within one 15-second ping interval. A session another replica holds after a switch-off stays open until the runner reconnects, but every sandbox create re-reads the switch, so it gets no new work.
- Revoking a runner whose session already dropped succeeds (`200`, state `revoked`).

## Reset a runner's local state

Do this when a runner's runs keep failing after an upgrade or after its Docker engine was reset. It ends every run in progress on the runner and keeps its identity, so it needs no new registration or claim.

1. Stop the service: `launchctl bootout gui/$(id -u)/com.wardyn.runnerd` on macOS, `systemctl --user stop wardyn-runnerd` on Linux. For the macOS package's agent (no `setup`): `launchctl bootout gui/$(id -u)/com.wardyn.runnerd.managed`.
2. List what this runner left on its engine. Every container and network a runner creates carries `wardyn.managed=true` and a `wardyn.runner-id` label holding its runner id. Set `RID` to the `runner_id` in this runner's `runner.json` first, so a second runner identity on the same engine is left alone:

   ```sh
   RID=<runner_id from runner.json>
   docker ps -a --filter label=wardyn.managed=true --filter "label=wardyn.runner-id=$RID" --format '{{.Names}}  {{.Label "wardyn.component"}}  {{.Status}}'
   ```

   These are the runs' `wardyn-agent-<run>` and `wardyn-proxy-<run>` containers, and any check container a stopped `serve` left.
3. Remove them, and the runs' networks:

   ```sh
   docker rm -f $(docker ps -aq --filter label=wardyn.managed=true --filter "label=wardyn.runner-id=$RID")
   docker network rm $(docker network ls -q --filter label=wardyn.managed=true --filter "label=wardyn.runner-id=$RID")
   ```

   Leave volumes alone: a drive's volume holds its files. The shared `wardyn-internal` network carries no runner label and stays.
4. Keep the state directory as it is (`~/Library/Application Support/wardyn/runner` on macOS, `~/.config/wardyn/runner` on Linux). `runner.json` is the runner's identity, and `spools/` and `offline/` hold audit records not yet delivered and what the runner still owes for its runs. Keep the CA file you gave setup: `serve` copies it into the state directory at every start.
5. Start the service: `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.wardyn.runnerd.plist` on macOS, `systemctl --user start wardyn-runnerd` on Linux. For the package's agent: `launchctl bootstrap gui/$(id -u) /Library/LaunchAgents/com.wardyn.runnerd.managed.plist`.

## Behind a shared ingress

Moved to [Behind a shared ingress](ingress-rate-limits.md): the rate limits on `/api/v1/runners/{id}/stream`, `/api/v1/runners/register` and `/api/v1/devices/enrol`.

### Trusted proxies

Moved to [Trusted proxies](ingress-rate-limits.md#trusted-proxies): `WARDYN_TRUSTED_PROXIES` and how the client address is chosen.

## Legacy org enrolment (deprecated)

- A full `wardynd` in member mode (topology m′) can still enrol into an org with `WARDYN_ORG_URL` and `WARDYN_ORG_ENROLMENT_TOKEN`; see [DESKTOP.md](../DESKTOP.md#enrolling-into-an-org-control-plane).
- Moving to a client-mode runner removes the laptop's own control plane and its audit chain.

| Action | Route | Who |
| --- | --- | --- |
| Mint a single-use token (72 hours) | `POST /api/v1/admin/devices/enrolment-tokens` | Admin |
| List enrolled devices | `GET /api/v1/admin/devices` | Security admin |
| Revoke a device | `DELETE /api/v1/admin/devices/{id}` | Security admin |

- The token TTL is `deviceEnrolmentTokenTTL` in [`internal/api/devices.go`](../../internal/api/devices.go); the audit rows are `device.enrolment_token.create`, `device.enrol` and `device.revoke` ([AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md#devices-hybrid-enrolment)).
- A revoked device is answered `401`, and every run-creating path on that laptop answers `503` until it is re-enrolled.
- `deviceAuth` ([`internal/api/devices_auth.go`](../../internal/api/devices_auth.go)) resolves a `wdd_` bearer to routes under `/api/v1/devices/{id}/*` only; a stolen credential can forge audit rows about that one device and nothing else (threat-model residuals #50–#52).
- Federation lag shows as `wardyn_org_federation_lag` on the laptop ([Monitoring](monitoring.md)) and `org_federation.lag` on its `/healthz`. A refused batch writes `device.audit.ingest` failure rows and halts the forwarder until `wardynd` restarts; an unreachable org produces neither.
