# Changelog

All notable changes to Wardyn are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); Wardyn is **pre-alpha**
and does not yet follow semantic versioning (interfaces are not stable).

This file holds `[Unreleased]` and the newest released minor line. Older releases, newest first:
[0.11](docs/releases/0.11.md), [0.10](docs/releases/0.10.md), [0.9](docs/releases/0.9.md), [0.8](docs/releases/0.8.md), [0.7](docs/releases/0.7.md),
[0.6](docs/releases/0.6.md), [0.5](docs/releases/0.5.md) and [0.4](docs/releases/0.4.md). **v0.3.1 and older live in
[CHANGELOG-ARCHIVE.md](CHANGELOG-ARCHIVE.md).**

## [Unreleased]

## [0.12.3] — 2026-12-31

### Before you upgrade

- **A folder-only runner no longer sends a hidden folder, `~/Library` on a Mac, or a whole home folder.** A saved choice such as `~/.dotfiles` or `~/.config/nvim` is refused. A folder inside a hidden one can still be shared: start the runner with the hidden folder as a `--folder-root`. That shares every folder in it, so `~/.config` also shares `~/.config/autostart`. The hidden folder itself is never sent. End runs that use such a folder with **Both ways** before you upgrade the runner: their changes would not come back.
- **`ghcr.io/cjohnstoniv/wardynd:latest` now names the newest final release.** Before, it followed `main` and could hold unreleased code. To follow `main`, use a `sha-<commit>` tag (#4194).
- **Custom image builds:** a build that sets its own `CODEX_VERSION`, `NPM_VERSION` or `PNPM_VERSION` must now also set the matching sha256 build arguments. A registry mirror must serve the same package files as npmjs.
- **Turning on `runner_resident_sandbox` in the provider settings answers 400.** The setting never had an effect. A stored `true` still loads, and a site configuration file that sets it still applies, without storing it.
- **Update your runners too.** The fix for a run whose task never reached its runner needs a runner of this release.

### Security

- `install.sh` checks the compose file against the release's checksums before it installs it. A release before 0.12.3 lists no checksum for that file, and the installer says so.
- A new install's admin token comes from the operating system's random source.
- Wardyn's image builds check npm packages by sha256 and run no install scripts of dependencies.
- Each audit export that reads the trail writes an `audit.export` row: who asked, with which filter, and how many rows were sent.
- A runner on native Linux warns once at start when `WARDYN_RELAY_ALLOWED_SOURCES` is not set, because its run relay then accepts any container on that computer.
- A folder-only runner refuses to send or bring back a hidden folder or a Mac home's `Library` below a shared folder, a home folder, and a folder above one. A run could change files there that start programs at the next sign-in.

### Fixed

- A release run reads an image tag it has just written up to ten times, six seconds apart. Before, it failed when the registry did not show the tag at once.
- The guide to a runner's lost connection said that a run's network is stopped when its token lapses. Since 0.11.0 it is paused, and comes back by itself after a reconnect within a day.
- A run whose runner never received its task, because the server stopped while it was starting the run, now ends and its sandbox is removed (#4907).
- A queued run waits, instead of failing, while its runner reconnects and recording is required.
- A log upload from during a run no longer replaces the final log when it arrives late. One at the 64 MiB upload limit still can.
- The list of governance requests reads your own requests first, so other people's no longer push them out.
- Pausing a Windows VM run is refused. A pause would freeze it under a person at its desktop (#4561).
- An audit event without an id is no longer stored again each time the audit spool is replayed, and a spool emptied and filled again by another process is read from its start. When the spool's cursor file stops the drain, the log names that file.
- The kernel event sensor no longer misses an export file renamed twice in quick succession, or reads the end of a truncated one twice.
- `wardyn run logs` waits for a completion row that arrives late, and keeps rows of the same time in order.
- Folder sync: a canceled copy check is no longer reported as a changed file, a very long name can be kept beside another copy, a failed `git diff` is no longer reported as staged changes, and a kept review branch that moves is not lost.
- Console: a finished run's recording shows once it is stored, the note about hidden runs shows only where its counts match the list, and a demo's Start waits until its stored run is read.
- The restore rehearsal can read its database address from a file, `WARDYN_REHEARSE_PG_DSN_FILE`.
- `AUTHORS` lists the maintainers. Contributors keep the copyright in their contributions (#4844).
- The console's development tools now use minimatch 11.0.25 (GHSA-p9q2-3w37-w9wr) and ws 8.23.4 (GHSA-25qv-j4h4-x525, GHSA-w7p6-25gg-jppr). Nothing shipped changes.

## [0.12.2] — 2026-12-26

A patch release of the 0.12 line that corrects faults found in reviews of 0.12.0 and 0.12.1. It adds no database
migration. Read "Before you upgrade", because a few scripts and refusals changed.

### Before you upgrade

- **`make reset-all` asks separately before it stops a host-mode `wardynd`.** Without a terminal, set `WARDYN_FORCE_STOP_HOST=1` when one is running, or it exits 2 and removes nothing.
- **`make setup`, `make reset`, `make reset-all` and `scripts/up.sh up` run one at a time for each account.** A second one stops and says so. On a machine with neither `flock` nor `perl` there is only a warning, so run them one at a time yourself.
- **`install-cli.ps1` run as a file exits 1 when the install fails.** Before, it could exit 0.
- **Desktop package candidates:** a candidate `.deb` is now numbered so that the final release is an upgrade. A device that has an old-style candidate of some version needs one downgrade to install the final release of that same version: `apt install --allow-downgrades`.
- **During a rolling upgrade**, confirming a drive move in the console can answer 400 when an older server gets the request. Try again when all servers run this release.
- **`wardyn runner list` fails on a rate limit or an expired sign-in** while it reads the runners on remote servers. Before, it listed only the others and reported success.

### Security

- An operator is sent another person's terminal output only once the read is recorded in the audit log. When it cannot be recorded, the read answers 503.
- An identity controller's change that names a forbidden field is refused and audited, even when the value is null.
- A member folder mount that holds gcloud application default credentials is refused.
- When a run ends on Kubernetes, an extra container's Service is deleted only when it belongs to that run.
- A console delete is refused when another tab has signed in as someone else since the page was loaded.

### Fixed

**Runs**

- A run whose proxy is replaced counts the model tokens recorded during the swap before it accepts another model call. Before, it could go past its token budget.
- When a runner connects, Wardyn looks at once for starts that were interrupted on it, past the usual grace period, and ends the ones the runner does not have. Before, their slots stayed taken until the next hourly check (#4885).
- A run that requires recording waits up to 15 seconds for a runner that is reconnecting, instead of failing at once.
- A run marked as kept is no longer ended by a cleanup that had already begun.
- A finished run no longer waits for a log upload that began while it was running.
- A run admitted from the queue counts toward its owner's waiting limit until it starts.
- A refused workload restart is recorded on the workload, for the version it was decided for.
- A run that stays stopped after a failed Resume is no longer ended by its tree's token budget.
- The placement warning names the disk that a run asks for.

**Drives and sync**

- The console refuses to confirm a drive move when the drive was changed or deleted while the warning was open (#4904). An API client gets the same check when it sends `expected_updated_at`.
- `wardyn sync --git` checks that the sandbox still has a commit before it skips sending it.
- `wardyn sync --pull-commits` keeps commits that would be lost from the review branch on a new branch, and says so.
- A file that changes while it is pulled is read again, and refused if it keeps changing. A log that only grows is still brought back. A growing file is listed when only its first part was brought back. Once the reads thrown away in a pass add up to more than `--max-pull-bytes`, the remaining files are left for the next pass.
- `wardyn sync --git` finishes a repository setup that an earlier send left incomplete. It stops instead when finishing would reset an index that may hold staged changes.
- A path deleted first as a file and later as a folder is kept twice, so `--watch` no longer fails on each pass.

**Runners and local VMs**

- A restarted Docker runner reports runs that still use an old relay address (#4874). A connected runner reports a lost relay even while Docker is not running.
- A kept run can get a new proxy after an upgrade when an earlier runner had saved an error for a repeated stop that had in fact worked (#4875).
- A failed move at the end of a drive fill is reported as a copy failure (#4872).
- The VM guest sensor tries again when it cannot write its ready file (#4873).
- The Kubernetes fit check counts the disk of extra containers (#4891), and long container names no longer lose their usage readings.
- A command in a VM returns within about half a minute even when a background process keeps writing to its output. If that output never pauses, a message says that the rest was cut off. A paused reader still gets everything.

**Audit and telemetry**

- The proxy sends batches of egress decisions again that were refused while a run's token had lapsed. It can keep its own batches in a spool while there is room.
- The server notices many more cases in which another process has emptied and refilled the audit spool file, and reads the waiting rows again. The server's log says when a replaced file may have held waiting rows.
- Kernel events written just before an export file is rotated are read.
- An elevation that expires keeps its approval's id when the approval cannot be read.
- `-migrate-only` and other maintenance modes work with `pool_min_conns` in the database URL.

**Console**

- Characters typed with Option on a Mac reach the browser desktop.
- New Run: a slow answer to Launch no longer discards later edits. Leaving macOS restores the CPU and memory you had set. Review holds Launch for an unapplied run document, an invalid limit or a missing start time, and an open launch dialog checks an old answer again.
- New Run keeps a typed drive size or service number when you leave its step, and asks before it drops a draft you changed after Launch. When you change the draft while a repeating schedule is being created, a message says that it was.
- Runs: a long search can be cleared. Totals, waiting decisions and age groups are right, and an empty view no longer points at hidden runs of another kind.
- Schedules show their time zone. Schedules and capacity refresh while the page is open, and say when their figures are old. A run's page looks again for its recording shortly after the run ends.
- A demo that was started again is no longer lost to a late answer about the earlier one.
- The AWS sign-in role picker can no longer submit a role that is not shown.
- Confirming a workload's deletion can no longer move to another workload, and a linked workload past the first 1000 opens.

**Command line**

- `wardyn run logs --follow` waits for a completion line that is still expected after a run has ended, and warns when it does not arrive.
- With `--local-folder` and `--wait`, `--timeout` also covers the connection and the first sync.
- `wardyn workspace create` keeps the order given across `--add` and `--attach`.
- Deleting a source in use names the workspaces it would leave with none, instead of suggesting force.

**Install and packages**

- A setting added to an `.env` with no line end at its end goes on its own line.
- The Compose file passes `WARDYN_OIDC_SESSION_RENEW_CAP` to `wardynd`.
- When you agree to stop a host-mode `wardynd`, reset waits up to 90 seconds for it to exit, and removes nothing if it is still running.
- Reset names the containers it finds still using a volume it could not remove.
- The desktop package is built from one commit, always for Linux.
- An upgrade of the managed macOS package tries again to start the runner agent, and logs a failure.

### Documentation

- The warm pool guide says what CI now measures: a warm start against a cold one with the image already on the node.
- The pod hardening guide names the jobs that run the agent images with a read-only root.
- The runner guide says how to tell a macOS package candidate from the final release, and how to stop and start the managed agent.

### Known issues

- The macOS fixes in this release have not been tried on a real Mac.
- The agent images are built from Debian trixie. Debian has published no fix yet for the open git CVEs, and the images take it at the first build after it does.
- A start interrupted after its sandbox was created can leave the run without a task until someone stops it (#4907).

## [0.12.1] — 2026-12-24

The first patch release of the 0.12 line. It adds no database migration. It corrects faults in 0.12.0 and
in older releases, and closes gaps in checks that Wardyn already made. Several inputs that were accepted before are now
refused, and some exit codes changed, so read "Before you upgrade". Upgrading from 0.11.x, read the 0.12.0 section first.

### Before you upgrade

**Images and runners**

- **Update the agent images, the runners and the Linux VM guest image together with `wardynd`.** The mirror configuration, large held tool calls, the recorded output copy on Kubernetes and several VM fixes need both halves from this release. An older agent image still cuts a held tool call short, and a newer one with an older proxy can be refused a call over about 16 KiB.
- **Azure Container Registry image checks with a workload identity:** let `wardynd` reach `<name>.<region>.data.azurecr.io` and `<account>.blob.core.windows.net`. Azure sends image downloads there, and Wardyn now follows that one redirect.
- **Mirror configuration:** a run now gets a package tool's mirror file only when its allowlist names that ecosystem. A run that can still reach an unlisted host gets the others where no file exists, and any other run gets none. If a tool relied on a mirror file its allowlist did not name, add the ecosystem's host or the mirror to the allowlist.
- **Environment builds** refuse a `git://` repository URL; use `https://`. A build whose log names no digest for the pushed image fails and says what to change.
- **`wardyn setup vault`** installs Kata Containers 4.5.0 by default instead of the newest release, and refuses an archive whose sha256 does not match. If you set `WARDYN_KATA_VERSION`, also set `WARDYN_KATA_SHA256`: without it, the archive is not checked.

**One-line and Compose installs**

- **The one-line installer replaces the published database password with a random one**, on a new install and on the first upgrade that finds no `WARDYN_PG_PASSWORD` in `.env`. Give host tools that connect to that database the new value. An older compose file started by hand on the same volume cannot sign in until you set the old password again. A stack started from a checkout keeps the published password.
- **An upgrade keeps a `WARDYN_WARDYND_IMAGE` or `WARDYN_PROXY_IMAGE` that points at your own registry.** Mirror the new release and change the tag yourself.
- **The Compose file now passes seventeen more settings to `wardynd`, so one already in your `.env` takes effect.** They are `WARDYN_GOVERNANCE_SECOND_HUMAN`, `WARDYN_GOVERNANCE_MIN_APPROVALS`, `WARDYN_GOVERN_ADMIN_RUNS`, `WARDYN_AUDIT_STRICT`, `WARDYN_SSO_ONLY`, `WARDYN_API_TOKEN_MAX_TTL`, `WARDYN_TRUSTED_PROXIES`, `WARDYN_KEK_REQUIRED`, `WARDYN_BROWSER_LOCKDOWN`, `WARDYN_EGRESS_PORT_RULE`, `WARDYN_REQUIRE_OPERATOR_SET_EGRESS`, `WARDYN_SERVICE_TOKEN_MAX_TTL`, `WARDYN_OIDC_SESSION_IDLE_TIMEOUT`, `WARDYN_SSH_POST_QUANTUM`, `WARDYN_AUDIT_SEAL`, `WARDYN_AUDIT_REQUIRE_HYBRID` and `WARDYN_RUN_MAX_AGE`. `WARDYN_SSO_ONLY=true` refuses to start on Compose, which always sets an admin token, and `WARDYN_KEK_REQUIRED=true` refuses without a key service or an external store.
- **`make setup` and `scripts/run-host.sh` stop on a `WARDYN_AGE_KEY` line they cannot read** and name the line to write. With two such lines, `run-host.sh` now uses the last one, as Compose does. Before you upgrade a host-mode install with two different keys, keep only the key in use.
- **`make reset` and `make reset-all` now read `WARDYN_NS` from the Compose `.env` too**, so check which stack that names. A value in the environment still wins.

**Desktop tier**

- **A desktop with no `WARDYN_WARDYND_IMAGE` now runs the image of its own release, never `:latest`,** and warns. Enrolment uses the same image, so pre-seed that tag on a device without network.
- **Run `install.sh` once more on a trial device enrolled from a checkout**, or from any bundle that another account can write. The scheduled job then runs a copy owned by root, so run it again after each later update of the checkout.
- **Upgrading the `.deb` from 0.12.0 or earlier takes the stack down once more**, because the installed package's own script runs. Later upgrades keep it running.
- **The launcher refuses** a linked settings file when another account can write a directory on the way to it, and a single-quoted value in `wardyn.env` that holds an escaped quote. Use double quotes there.
- **User desktop mode (`WARDYN_USER_DESKTOP`) refuses to start on the published demo admin token, or when nothing separates admins from users.** Set `WARDYN_OIDC_ROLE_MAP` or `WARDYN_OIDC_OPERATOR_EMAILS`.

**Boot and settings**

- **`WARDYN_AUDIT_STRICT`:** `wardynd` refuses to start when its audit spool file cannot be opened. Fix the path, or set `-audit-spool=` to run strict audit without a spool.
- **Sync deny patterns:** boot refuses a malformed pattern, or a named class such as `[[:alpha:]]`, in `WARDYN_SYNC_DENY`; a policy's `local_folders.deny` refuses it too. `[!x]` now means "any character but x", as in git, so check patterns that use it.
- **`WARDYN_PEER_URL`** must be `https://<host>:<port>` with no path. Any other value is ignored with a warning, and other replicas then show this one's runners as offline.
- **Split-role installs (`WARDYN_PG_MIGRATE_DSN` set):** the application role needs `SELECT` and `UPDATE` on `run_support_grants`. The support session sweep now fails without them, where it found nothing before.
- **Helm:** pods of runs in the release namespace can no longer reach the console port. `terminationGracePeriodSeconds` is never rendered below 85. With `wardynd`'s own TLS the ServiceMonitor scrapes over HTTPS, so set `metrics.serviceMonitor.tlsConfig` to what verifies the certificate.
- **Audit webhook sink:** a batch answered with a redirect, or with a 4xx other than 408 or 429, is dropped at once instead of retried. Make sure the configured address does not redirect.
- **Runner proxy URL:** `wardyn-runnerd setup` and `runnerd.json` refuse a proxy URL with an `@` after the first `/`, `?` or `#`.

**Runs and workspaces**

- **Member folder mounts:** a folder that directly holds login files, such as a home folder or its `.config`, is refused when the workspace is saved and when it is mounted. Mount the project folder itself.
- **Required recording:** a run is stopped before it starts when Wardyn cannot check that its runner records, for example while the runner is briefly offline.
- **Required desktop watermark:** a run's desktop can no longer be opened in a window on a person's own computer or Mac, and creating a run that asks for such a window answers `403`. Watch it from the run page.
- **Blocked clipboard copy-out:** a desktop viewer must use 32-bit pixels. The console's viewer does.
- **`tool_approvals: hold`** is refused when the run includes `codex-cli` with a task of its own, as it already was for `codex-cli` alone.
- **A held tool call over 32 KiB is refused,** and the agent is told to split it. A tool rule still decides a call of any size.
- **Record and verify sessions** fail when the workspace's chosen image is refused or cannot be used, where they ran in the default agent image before.
- **Reviving your own run** is refused with `groups_snapshot_stale` when a restriction names a group and your group list is out of date. Sign in again and retry.
- **Docker:** a sandbox whose host folder now resolves elsewhere than at create does not start; put the folder back. A sandbox made by an earlier release starts with a warning.
- **macOS VMs:** a run with a writable disk drive now also reserves the space the drive can still grow into. With a new 64 GiB drive the Mac needs 120 GiB free.
- **Moving a run** is refused when its carried files would be written into a mounted host folder.

**Administration and the API**

- **Azure DevOps:** every `*.dev.azure.com` host now counts as Azure DevOps Services, which takes no shared token. A run that uses such an address needs its owner's own sign-in or token.
- **Assistant:** changing a model provider's address or kind, unpairing it from Claude Code or removing it drops its approval for the assistant. Mark it again. `wardyn site-config set` now leaves the assistant settings as stored and warns when the file's differ.
- **`wardyn governance set --prune`** leaves the unit admins and restrictions alone when the file has no such section. To remove them all, write the section empty.
- **Approvals:** approving any request answers `503 run_unreadable` when its run cannot be read; a deny still works. An approval during a workspace record session adds a lasting egress requirement only when a security admin, an admin or the workspace's owner gives it.
- **New refusals on saves:** a portal whose client id or audience an inbound trust already uses, a user type id that a live API token carries, a component's wildcard host that covers a model provider's alias host, and a drive edit when the drive changed meanwhile (`409 user_drive_stale`).
- **Request bodies:** a body the server reads in full that stops arriving for 60 seconds, or takes longer in all than its size allows, is answered `408 request_body_timeout`. The limit follows the size the endpoint allows: 572 seconds for 8 MiB.
- **Recovery:** a recovery manifest over 256 MiB is refused when it is written.

**Command line and scripts**

- **Exit codes:**
  - `wardyn run kill` exits 5 when its answer is cut off or empty.
  - `wardyn-runnerd drive open` exits 6 when its write back worked but some items did not go to the drive, and 1 when its write back is stopped after Return.
  - A drive fill ends with 8 when it sees that another run wrote to the folder meanwhile, and with 9 for a repository with a top-level `.wardyn-fill`.
  - `make stop-host` fails when the running daemon belongs to another checkout (`scripts/stop-host.sh` itself exits 1). `make reset-all` exits non-zero when a step was left undone, and `make reset` when its Postgres, audit or recordings volume is still there.
- **YAML files:** the CLI refuses a number with a leading zero, such as `0600`, or a binary one, such as `0b101`. Write it in decimal.
- **`wardyn setup proxy-relay --target-host`** takes a loopback address only.
- **`wardyn-rec`** no longer has a `-run-token` flag and ignores `WARDYN_RUN_TOKEN`. The run's proxy adds the token.

### Security

- The permission tool follows the approval that its own call raised, never another call's.
- A held tool call is shown to the approver whole.
- When a site requires the desktop watermark, a window already open on a person's computer or Mac closes at its next check.
- When someone stops sponsoring a service identity, their open terminals, desktops and app sessions on its runs are checked again at once and end. An app ticket asked for meanwhile is refused.
- **Browser desktop images (`agent-novnc`, `agent-novnc-signin`):** the VNC server library carries the upstream fix for CVE-2026-157866. Before, a viewer who could open a desktop could overflow its server's memory with a crafted pixel format. Debian has no fixed package yet, so a scanner still reports the CVE on them.
- A run that has ended no longer accepts a late agent start: the server that started the agent stops it.
- A resume that a server restart interrupts no longer leaves the agent running while the run reads paused.
- When a credential revoke fails for a run that was kept or lost, it is tried up to five times, instead of waiting for the grace period or a restart.
- A person's Azure DevOps sign-in, Azure DevOps token and model provider credential are read only from their own stored entry.
- A credential sign-in opened from another site asks you to continue first.
- An image build started before a workspace changed owner no longer sets that workspace's image.
- A devcontainer build's image is pulled by the digest its own build reported. `make setup` checks and uses the image it pulled by digest too.
- Wardyn reuses and deletes only a run's own SPIRE entries, and an expired SPIRE token adds to a run's audit trail only when Wardyn issued it for that run.
- Clearing the MDM device CA also stops a certificate report already in progress from being stored.
- A Mac signs its device proof only with identities that can be a device certificate.
- Members see less of an admin's setup: the checklist says only whether a provided integration is ready, workspace overrides follow the same read rules as requirements, and the pool list leaves out who labelled or drained a runner. A security reader no longer sees extra containers' images on other people's workloads.
- An `X-Forwarded-For` header of any length no longer hides the client's address from the audit log and the rate limits.
- A full inbound rate-limit table no longer gives a caller a fresh burst.
- Runner events that each write an audit row are rate limited, and reports of runs the organisation does not know are no longer stored past their limit.
- A run's own assistant events cannot set the fields the server fills in, whatever their letter case.
- With kernel enforcement on, the agent can no longer trace the process that watches the policy, whatever the node's ptrace setting.
- The egress proxy keeps unsent decisions only in a directory that belongs to its own account and is closed to others.
- A held secret in a decision record is masked before a long field is cut.
- A decision record cannot take the run span's own id, and one record in a batch has the same 1 MiB limit as a single one.
- Egress decisions waiting to be sent are kept when the run token is refused after a long outage. Before, they were dropped.
- A VM run can hold at most 1,024 open connections on port 80.
- Sandboxes: an agent container that reports no configuration is refused, instead of started with an unknown recording setting.
- A recording replay whose client reads far too slowly is cut, so it cannot hold a replay slot for hours.
- An Azure Key Vault listing that is not whole now fails, so a rotation or an erasure cannot miss entries (#4762).
- `wardyn secret set` no longer shows a typed secret.
- `wardyn runner setup` keeps control-plane secrets in its environment from `wardyn-runnerd`.
- `wardyn run forward` never sends a terminal ticket.
- `wardyn setup proxy-relay` limits open connections to 1,024 and closes one that is idle for 30 minutes.
- The `git_credential` check in `examples/workspaces/probes.sh` prints only its outcome.
- Values that setup and `install.sh` write to `.env` no longer appear in the process list.
- The desktop launcher makes `wardyn.env` private when it takes the admin token from it, and warns about a missing or demo token when local mode is off.
- The Mac runner package's installer script takes no path from its environment.
- When a release builds or promotes images, the release tag is written last, after the signature, SBOM and provenance are in place, and is never moved. A manual publish from a branch can no longer write a release tag.
- Boot and run warnings are new for: an approval webhook on plain `http`, a Kubernetes runner with no denied API server, pod or Service addresses, and an upstream proxy whose host name or address is in the runner's hard deny.

### Changed

- **Agent images without asciinema upload their log while the run is going**, after 5 minutes and then at growing intervals up to 12 hours. A sandbox lost before the first upload still leaves no recording (#4810).
- A managed desktop applies `site-config.json` when the file or the stored settings changed, instead of every five minutes with an audit row each time. The file still wins over a change made in the console (#4829).
- An approval request waits at most 1 second for its approval rules, then shows as pending while they go on. A rule that is not decided within its 3 seconds leaves the approval for a person, with an `approval.policy.skip` row (#4775).
- Repeated refused sign-ins are folded per person, reason and path, so refusals from several sources at once each get one summary row (#4778).
- The summary row of repeated refused dry runs lists what the later attempts asked for.
- `max_scope` on a listed approval is the widest scope the server accepts for that kind under the unit's rule.
- A grant that can only review pull requests is marked as a write in the console.
- The redirect test in the setup network step answers `422 egress_redirect_refused`, with the reason, for a redirect that runs would refuse.
- `wardyn_approval_expiry_row_failures_total` is a new metric. It counts approvals that a sweep could not expire; such a row no longer makes the whole sweep read as failed (#4840).
- The Go client gains `TakeOverApproval`, `HandBackApproval`, `DeclineTakeover` and `CloseStaleApproval` (#4806).

### Fixed

**Runs**

- A database outage no longer fails a run whose start is still in progress on another server. The sweep now waits 75 seconds and ends the run only when no server has shown a sign of life since. A run left behind by a crashed server is therefore failed a few minutes later, not at the next start (#4781).
- A run whose task its runner never received is now ended once the runner's own report shows that. Before, it could hold its place in the pool until something else ended it.
- A run kept for its files keeps them when its interrupted setup is cleaned up, or when its agent never started. The run page no longer offers Extend on a lost run that has no end, which would have set one.
- A revive refused at its last step no longer changes the run's stored secret record.
- A server restart just after a workload's new run joined the queue no longer leaves a run the workload does not know about, or starts a second one.
- When a workload's replacement waits in the queue and then fails or is stopped before it ran, the workload goes back to the run still serving, and the next apply tries again. In a pool with no room for both, the old run ends first, so nothing serves until a replacement starts. `wardyn apply` reports a replacement refused at once; one that fails later shows on the workload.
- Restoring a workload's earlier run, or erasing its owner, can no longer deadlock with a launch of the same workload.
- A run whose proxy was replaced is held at its model token budget, a child run at its own, where the runner can hold it.
- Pausing a schedule shows the run that was booked just before the pause.
- A run whose credentials need a runner with a certain security posture is no longer refused at launch, before a runner is chosen. It is judged once it has its runner.
- An MCP server stuck in a restart is marked failed after 60 seconds.
- Reading a sandbox's files or resource use ends at its time limit, also when the command prints nothing.
- When an idle stop cannot stop the sandbox, the audit row names the sandbox among the failed steps.
- Saving a workspace again on the same prewrapped image keeps its built image (#4770).
- A workspace scan counts a repeated secret name once, so many reads of one name no longer push out others.
- A run's event stream that reconnects after a server restart, before the new server has recorded events for the run, no longer misses the next ones. With several replicas, `ready` is no longer lost or late when a run ends quickly, and a `failed` event leaves out its reason when the replica does not know it.
- A run's output says `dropped`, not `trimmed`, when a follow-up read starts at output the server dropped.
- `wardyn sync --watch` keeps both copies when it deletes the same path twice.

**Approvals**

- A dry-run approval rule that cannot be matched, or is slow, no longer stops a live rule. A decision refused late is recorded with the refusal's reason.
- The reason typed when closing a stale approval is kept in the audit log.
- Audit rows for a hand-back follow the rows of the take-over it ends, on any replica, and each recording gap has one resume row.
- An elevation's approval that replaces an ended one deletes the ended row and records its expiry together.
- Approving a held inbound trust can no longer deadlock with a session cut (#4276).
- Setup counts failed approval notifications on removed channels too, delays under a second are kept, and the expiry warning is skipped when expiry is off.

**Proxy**

- A model request that Wardyn signs again for AWS stops counting against the run's inspection budget once AWS has answered. Before, long streams could cause other requests to be refused (#4052).
- A request body is let go together with its share of the memory budget, also after a cancelled HTTP/2 send.
- A desktop VM's connection to a host the organisation serves counts once against the run's tunnel limit, not twice.
- The proxy keeps at most 28 MiB of unsent decisions, so they fit its temporary space on Docker.

**Runners and local VMs**

- Repeating a stop that was queued while the runner was offline, and applied when it came back, succeeds. Before, the runner answered each repeat with an error, so the run kept its sandbox entry, the audit log gained a failed `sandbox.orphan.sweep` row as often as once a minute, and a kept run could be refused a new proxy. This needs the runner updated; a kept run already refused one stays refused.
- A Docker runner that restarts reconnects the runs already going on it. Before, each of them could no longer renew its access to the organisation and lost its network about an hour after the restart, unless another run started on that computer first. Every runner upgrade is such a restart. A run whose proxy was started with another relay address than the runner now uses is not reconnected. The fault dates from 0.10.0.
- Kubernetes: a terminal opened after the agent's container has ended is refused with a clear message (#4256).
- Kubernetes: a recorded run's output reads as complete only when the recorder finished its copy, under `kernel.enforce` too. It needs an updated agent image (#4524).
- Kubernetes: a folder is brought back after the agent exits only when both containers have the same volumes mounted there.
- Kubernetes: a proxy stop that cannot be confirmed yet, such as on a node that is down, no longer keeps the whole runner offline.
- Docker: stopping a run works when its proxy was started by an older runner and the run's local record cannot be read. A stop that arrives after a revive is recorded as its own, so the run ends without waiting for its lease, and a proxy stopped while it starts keeps no access to the local model relay (#4712).
- Docker: the second read of a finished command sends the same headers as the first (#4418).
- A refused restart of a run's proxy no longer says that the run keeps its proxy when the runner has stopped it, or when its answer never arrived.
- A run can be revived again after its runner failed once to save the start of the agent.
- A runner keeps its session when revoking it is refused because it is busy.
- Runner setup no longer passes `--org-ca-file` to a runner whose version it cannot read, so a rollback cannot fail on it (#4807).
- The managed Mac runner no longer uses the device-wide organisation when a person's own profile is damaged. It stays idle and says why (#4839).
- A macOS VM ends when its run ends, also after its runner restarted with macOS VMs off, and reads as stopped only once that is known. A Linux VM's network relay and folder shares are removed in that case too.
- A runner that stops early in a macOS VM start no longer keeps a VM slot or blocks the run from being created again. The next start removes VM probes and unfinished image conversions it left.
- `macos-vm` commands and `drive open` count Docker's memory as the runner does, and `macos-vm status` shows how far a base replacement is or why it failed. A refusal for disk space no longer shows the same number as needed and free.
- A command in a VM ends when its process ends, even if a background process keeps its output open. On a macOS VM, input that one terminal does not read no longer stalls the others. Both need updated guest agents.

**Drives**

- Saving a drive's settings can no longer undo a storage move that another admin made at the same moment. A confirmed move counts the allocations again before it is saved, and is refused when their number changed during the save.
- A drive can be filled from a repository of a workspace that also has a local folder, and a fill never replaces a file that another run writes meanwhile.
- `wardyn-runnerd drive open` reports what it did not write back, such as a new file whose name the drive already has, and keeps the folder. It names up to ten files of each kind and counts skipped items. With `--delete` it does the same for files deleted after the write back began (#4813). It compares the files with the bytes it sent before it moves the folder to the Trash, so a later edit is noticed even when size and time match.
- `wardyn drive set` writes only what differs, so an unchanged file from `drive get` applies again without a write. When a file names an existing drive's ID twice, the last entry stands.
- `wardyn drive member list` shows the unit that shares a team drive, and the delete help says that its files go for everyone there.
- The console's drive editor allocates a group again when it is put back after a failed save.
- The drive preview reads its lines as a launch does: the sign-in subject first, the email second or an empty line, then roles and groups. Its notes name every step of the order in which allocations apply (#4822, #4826).
- The refusal to move a drive's storage names the console's confirmation as well as the API's (#4783).

**Audit and telemetry**

- Rows that a maintenance command writes to the audit spool beside a running `wardynd` are no longer lost, and a waiting `wardynd` gives up on the file lock after a limit.
- When someone deletes the audit spool file, a running `wardynd` makes it again with the events still waiting in it, at its next append or drain pass. A restart before that, or another file already at that path, still loses them. The count of waiting events takes in those a maintenance command wrote on the next pass.
- When the audit row for deleted recordings cannot be written, it is tried again without counting a deletion twice, and a stop waits for that try.
- Hardened audit triggers are applied again even when a migration deadline closed the database session.
- When Wardyn cannot queue a run's GitHub token for hand-back, the audit row says `unknown` instead of `queued`.
- The audit webhook honours a collector's `Retry-After` up to 5 minutes, and still waits its own backoff when that is longer (#4819).
- The ground-truth sensor keeps its place in the export after a passing read error, starts again when it sees that the export was truncated, and reports the bytes it knows it skipped as `export_skipped_bytes`. Rotate the export by renaming: truncating it in place can still lose lines not yet read, and the start of a new export that fills quickly.
- The ground-truth sensor counts a batch as delivered only when the control plane confirms it. It retries a 408 or 429 and waits up to 30 seconds when asked to. Its last log line counts events posted, dropped and unconfirmed (#4819).
- A unit admin can filter the audit feed by a run that history retention deleted.
- A portal suspension or purge first tried before per-person keys existed can finish. It is recorded under the portal lifecycle, without the admin's name.
- Purging a person also clears them from the runners they minted for others or set the trust of.

**Recordings**

- A recording download, a support bundle and an audit export no longer fail under a umask that removes the owner's write permission (#4815).
- A plain log whose first line is ordinary JSON and ends within the first 4 KiB is served as text, not as a terminal recording. A first line of `{"version":2}` still reads as a recording.
- The run page looks for the run's own recording again for two minutes after the run ends, so a late upload appears without a reload, within the preview's size limit. A failed read is never shown as "no recording".

**Console**

- Setup drops a network test's result when the settings it shows have changed since. A refused or out-of-date test no longer counts, and Network shows as done only when every redirect was reached.
- Setup no longer reports a redirect as working when runs would refuse it.
- Editing the From of a saved egress redirect updates its ecosystem.
- The sign-in banners say connected only when the stored sign-in agrees, and the result still shows when the page loads slowly (#4824).
- End run no longer reports a failure when no answer came in time. It says that the run may still be ending and reads it again.
- A killed run's page and the runner revoke dialogs say that no more credentials are issued, instead of saying that they were revoked.
- The run page says when the audit trail could not be read or is incomplete, keeps what it had, and shows egress and mint counts as "at least" or "Unknown". It also counts failed connections.
- Kubernetes runs lost to an outage offer Revive.
- Changing view asks before it drops an unsaved draft, and no longer hangs on an address with a fragment.
- Signing in again on Compose, Workloads or a preview keeps the page and its draft.
- A terminal whose lease lapsed reconnects, and a slow clipboard no longer pastes twice.
- In the desktop viewer, characters typed with AltGr on Windows no longer arrive as Ctrl chords.
- A desktop file transfer has 30 minutes, not one.
- The Mac window panel says why the window closed, and asks to open it again only when that is possible.
- A profile's limits list required image signers and model budgets.
- Switching one capability's enforcement no longer turns off a kind that the open page does not know.
- An erasure that could not revoke Azure DevOps tokens says so and lists what finished.
- An empty tool rule no longer breaks the policy editor, and the policy summary says when traffic checks only alert.
- The policy written for an MCP server can reach the host that its secret is for.
- The Azure DevOps token lifetime fields follow a reload, and a notice of a held run that arrives early is no longer lost.
- The pool form shows an idle stop that never stops as 0, and the biggest run a pool can take comes from one runner.
- The Walls view shows moving traffic only on the line of a host whose allowed traffic was sampled, and labels the number under "Roads in" as allowed traffic (#4452, #4455).
- The Walls view no longer calls a run missing when the run list was cut short, and says when its counts may be out of date.
- New Run no longer lists scheduled and multi-agent runs as planned (#4823).
- The console now says when a desktop app's screen is recorded, that each person's Azure DevOps sign-in is stored, which stored Git keys a clone uses by itself, and that a member decides some tool-call approvals.

**Command line**

- `wardyn run kill` waits two minutes for a slow teardown instead of failing after 30 seconds. On a timeout, or an answer it cannot read, it says that the kill may still be running (#4799).
- A sign-in renewal that the CLI has sent is finished even when the command that started it ends first.
- YAML files keep a date as written.
- An input upload has ten minutes, so the largest input works on a slow line.
- `wardyn audit` and `wardyn run logs --follow=false` can show the events of a deleted run that the server still has, when the page asked for has any.
- `wardyn ssh-key ensure --path` says which commands do not read that key (#4804).
- Commands that replace a settings or state file write it to disk before the old one goes, so a power loss cannot leave a cut-off file (#4815).

**Install and reset**

- A second `install.sh` run in the same place, or a second desktop install or uninstall on one device, stops with a message while the first is working.
- Setup never replaces a secrets key it cannot read. Before, it could mint a new key, and the stored secrets were lost.
- The desktop launcher skips a quoted value that spans lines when it looks for another setting in `wardyn.env`. A setting it reads itself must still close its quote on the same line. It also warns when a managed `site-config.json` cannot be read.
- The desktop installer and its scheduled job remove a temporary key file that an interrupted install left.
- `make reset` and `make reset-all` no longer report a stale process id as a running daemon. They leave another checkout's daemon and its records alone, and remove nothing when a host-mode daemon started or stopped while the question about the removal waited (#4792).
- `make reset-all` stops with nothing removed when Docker does not answer its first questions, or when the list it showed you changed while it waited, a replaced test database included. Once removal has begun, a step that fails or that Docker does not confirm is named and the command exits with an error, so part may already be gone. A control-plane network that other containers still use stays, with a warning. Before, a volume it could not look up was shown as absent and still removed. `make reset` also stops when Docker does not answer before it starts, and does not start the stack again while its Postgres, audit or recordings volume is still there.

**Servers and administration**

- The health check no longer hangs on a slow runner.
- `wardynd` warns at start when SCIM is off with people still waiting for a purge, and about a `WARDYN_PROXY_STALE_CREDENTIAL_MAX` it does not use.
- `wardynd` warns at start about a `WARDYN_USER_WORKSPACE_ROOTS_MAP` entry keyed by an email address. Entries match the sign-in subject only, so such an entry does nothing.
- Restating a locked setting at false, 0 or empty is accepted.
- Helm: the pod's termination grace period is never below 85 seconds, also after an upgrade that carries over an older value (#4831).
- Helm: the ServiceMonitor scrapes over HTTPS when `wardynd` serves its own TLS. Before, that scrape failed.
- A person whose first sign-in stamp failed is placed in the right key domain, from their sign-in record.
- The recovery rehearsal's manifest names a Mac disk drive that is missing its image.

**Images, agents and tools**

- A run gets a package tool's mirror file for the ecosystems its allowlist names, in runs without a repository or starting folder too. A file of your own that it replaces is kept as `<file>.wardyn-saved`, with a number when that name is taken; one that cannot be kept is left as it is, and the run says so (#4618).
- Codex CLI: servers a run no longer lists are removed from its configuration, MCP servers on IPv6 addresses are no longer dropped, and a restart no longer writes a table twice (#4617, #4834).
- A very large tool call no longer ends tool approvals for the session.
- An over-long line from an MCP server no longer stops the host. It fails the call it answers when that call can be told from the line.
- The assistant relay notices when the agent program exits or stops reading during a turn.
- Azure DevOps scopes that the sign-in service returns in their long form are recognised, and a brief storage failure while renewing a sign-in no longer ends it (#4774).
- The oracle image installs the run's inspection certificate (#4836).
- Image checks that sign in to Azure Container Registry with a workload identity can read signed images there. Before, Azure's download redirect was refused. The token is not sent to the download host.

**CI and release**

- `make release-patch` publishes a draft only from the run that uploaded its files, and only when it holds exactly the files that version ships. The "Latest" label follows published final releases. An interrupted image promotion says how to finish it.
- `:latest` on the three agent images that have it moves only to a final release that completed as a whole, the same one for all three when the promotion succeeds.
- The nightly scan of published images covers the daemon, FIPS daemon, proxy and runner images too.
- Seven nightly jobs that do not hold a release now open an issue when they fail on `main`, unless one is already open (#4787, #4696).
- The store tests on Postgres run in two parts, so a slow machine is less likely to hit the job limit (#4761).
- The Kubernetes conformance job on kind now runs the case in which a narrowed proxy's container restarts (#4821).
- Nightly jobs now run the Codex sandbox check under gVisor and the Windows-only Go tests on Windows.
- The forward-port check covers a merged final tag of any 0.x line (#4789).

### Documentation

- The guides now say:
  - what someone with direct database access can change without an audit row, and when only the copy of the audit checkpoints outside Wardyn shows a rewrite. The `otlp` sink keeps no such copy;
  - that a missing policy stamp does not date an audit row, what outside services record for a person's own credential, and what erasing a person keeps;
  - that a portal's direct key fetch does not use `WARDYN_TRUSTED_CA_FILE`, and that a console portal's unit limits launches only;
  - that the link between a run's proxy and an MCP server's own proxy is plain HTTP, outside the post-quantum protection;
  - that image signature checks do not cover images Wardyn builds, and that a component's image is checked for the default architecture only;
  - that `detect_pii` blocks in `block` mode at the default severity, and that a rule's `max_scope` caps a deny too;
  - that an MCP server in its own sandbox needs a restart after an outage of more than an hour, and what an outage does to a service's lease (#4282);
  - that a later governance limit closes an open preview, and that turning AWS sign-in injection off is no longer a setting (#4283, #4849);
  - which programs leave a `noexec` `/tmp` on Docker and how to set `TMPDIR` for the others (#4621);
  - that a Mac package upgrade restarts the runner only for the person at the console, and that Rosetta cannot be installed in the base image's edit window yet (#4838);
  - that retention keeps a run's empty lock file until the run is erased (#4753);
  - which jobs and preview builds can run a branch's code with secrets (#4773).
- The GPL source offer labels its tables as linux/amd64 scans, says that newer images have no table yet, and is linked from NOTICE (#4666, #4832).
- **Corrections to earlier release notes** (the last six: #4846):
  - 0.11.0, governance changes that need a second person: the shared admin token is an exception. It writes a covered change directly and can approve a held one alone, a widening of the assistant settings included. Turning on inbound federation, and its trusts, still need a signed-in person.
  - 0.11.0, `WARDYN_GOVERNANCE_MIN_APPROVALS`: lowering it, or setting it to 0, applies to new proposals only. A held change keeps the count it was proposed with.
  - 0.11.0, rollback: writing site configuration on an earlier release also clears the CRL URLs, `mdm_device_cert_required`, `mdm_device_cert_match` and `machine_kind_denials` where that release does not know them. Set them again after you upgrade, and check `GET /api/v1/runners/settings`.
  - 0.11.0, Mac device CA: setting or clearing it reconnects each connected Mac runner at its next successful check, normally within about 5 seconds. While the server cannot read the setting, the runner keeps its previous one.
  - 0.10.0, migration `0294`: its trigger checks a marker in the transaction, not who writes.
  - 0.10.0 release candidates: wherever a note says "rolling upgrade", `wardynd` has none. Stop the old servers first.
  - 0.9.0: New Run can include more than one harness when an operator declares an image for the set.
  - 0.8.0: a new sign-in help link must be `https://`, the route is `POST /me/view`, and "Copy my changes" copies the whole document.
  - 0.7.0 and 0.7.8: docs/MEMBERS.md was replaced by [docs/USERS.md](docs/USERS.md). A console launch with the Barrier control untouched records `confinement_source` `defaulted`.
  - 0.6.0: the SSH admin override is stamped again at each sign-in and expires after `WARDYN_SSH_ROLE_TTL` (24 hours by default). It does not last until the key is deleted.
  - 0.5.0: the Integrations Tools tab and the `artifact_mirror` and `host_proxy` entries listed under Added are removals. A `generic` integration cannot be saved, so the migration note's rule for one applies to no save. An interactive run's task is its first prompt; the note that the server ignores it describes earlier releases.

### Known issues

- The macOS VM fixes in this release have not been tried on a real Mac.
- In the desktop viewer, characters typed with Option on a Mac still arrive with Alt held.
- Under `wardyn sync --watch`, a path that is deleted as a file and later as a folder cannot be kept, so that delete fails on each pass.
- During a drive fill, a file that another run adds under another name stays beside the clone, and the fill reports success. Keep other runs off the drive until the fill ends.
- The agent images are still built from Debian trixie, so the known issue listed for 0.12.0 about CVEs with no fixed Debian version applies to them too.

## [0.12.0] — 2026-12-23

Runs can start other runs, and pods that another controller starts can run under Wardyn's rules. An agent can start
child runs within its parent's policy and token budget. On Kubernetes, a platform's own controller can start a pod
under a run's governance, and an extra container can run in a pod of its own behind the run's proxy. Governance profiles
can cap a run's model tokens and calls per minute, policies can refuse an MCP tool call by its arguments, and MCP tool
descriptions are pinned. A service identity can have co-sponsors, and a CI job can exchange its provider token for a
run-only API token. An AWS sign-in no longer needs a sandbox, a request that must be audited is sent only once its
record is kept, and `GET /runs/{id}/output` says when the output captured so far has been flushed. New age keys are hybrid post-quantum
keys.

This is the first final release of the 0.12 line, after five release candidates. It ships the 0.12.0-rc.5 code with the
fixes listed under "Security fixes since 0.12.0-rc.5" and "Fixed since 0.12.0-rc.5". Upgrading from 0.11.x, read the 0.12.0-rc.1 to 0.12.0-rc.5 sections of the
[v0.12.0 changelog](https://github.com/cjohnstoniv/wardyn/blob/v0.12.0/CHANGELOG.md), newest first: they list every
change in detail, and a later candidate's correction replaces the earlier text. From 0.11.0, read "Before you upgrade"
and the changed defaults of the 0.11.1 and 0.11.2 sections in
[docs/releases/0.11.md](docs/releases/0.11.md) first, and from 0.11.1 those of 0.11.2. You need not deploy the
releases in between.

### Before you upgrade

Each entry names the candidate whose section has the detail.

- **Take a database backup, and stop every older server before the first new one starts**, as the chart's `Recreate`
  rollout does. With older servers still running, a Key Vault credential can be read at the wrong version (rc.3) and a
  person's recordings erasure can go unrecorded (rc.2).
- **Recordings erasures:** after the upgrade, repeat each person's earlier `recordings` erasure once. Until then, a run
  that retention deletes keeps its creator's name on its tombstone. A run an older sweep already deleted with no creator
  needs its recording deleted by hand (rc.2).
- **Azure Key Vault store:** run `wardynd -reconcile` a day after upgrading (rc.3).
- **Vault Transit:** boot now stops unless Vault refuses a wrap presented under another row's associated data with its
  own "message authentication failed" answer (rc.1).
- **Helm chart:** the generated cluster-scoped names change. Save the release's cluster-scoped object list from
  `helm get manifest` first and compare it afterwards (rc.5).
- **Boot refusals:** check for a negative `WARDYN_API_TOKEN_MAX_TTL` or `WARDYN_ROLE_STAMP_TTL`, an OTLP audit-sink
  header that `net/http` would refuse, and a `WARDYN_REGISTRY_ACR_IDENTITY_HOSTS` registry name with other characters than
  letters and digits, apart from a domain name label's one `-<hash>` (rc.5).
- **Policies:** a secret or `api_key` grant that names `github-app-id` or `github-app-key` is refused, and so is a
  `read_refs` entry with an intermediate component that starts with a dot or ends in `.lock`. A run whose grants on one
  repository combine into more `read_refs` entries than one list may hold fails at dispatch (rc.5).
- **Extra containers that share the agent's sandbox** are refused when a profile or wall requires recording, or
  when a server that keeps recordings resolves the run's policy or the organisation's default above off. An extra container that speaks HTTP can run in a pod of its own instead, with `network` set
  to `proxied`, on the server's own Kubernetes where the runs namespace proves NetworkPolicy enforced (rc.1).
- **Brokered MCP servers:** a JSON answer over 10 MiB is refused, and one event over 10 MiB ends an event stream. Split
  larger results into smaller events. Upgrade registered runners before you use tool pins or `tool_arg_rules` (rc.1).
- **Organisation MCP servers whose key starts `own-`:** rename them (rc.1).
- **Runs with a `client` or `environment`** are refused with `503` while an older server, or a session under the server's
  own database login that cannot be told apart from one, is connected (rc.5).
- **API clients:** `GET /api/v1/templates`, `/governance/requests` and `/model-providers/credentials` now return 200 rows
  unless asked for more, at most 1000. Read further pages with `offset` while `X-Wardyn-Truncated` is set (rc.1). In the
  Go SDK, `RunWorkload` can no longer be compared with `==` or used as a map key (rc.5).
- **Desktop with member mode or sign-in:** the launcher does not start until `/etc/wardyn/secret.env` is present and the
  `WARDYN_ADMIN_TOKEN` in force has at least 32 bytes and is not the published demo token. Member mode has had this check
  since rc.4; a desktop with sign-in configured has it from this release. Set the token before you install this package:
  until then a stack that is already running keeps its previous settings, and the launcher cannot update it.
- **Pending approvals:** an approval-rule edit pending at the upgrade is answered stale and must be proposed again
  (rc.1), and so must a held service identity resume whose suspension names who made it (rc.5).
- **Bedrock with AWS sign-in:** a 0.11.x run needs no restart for this upgrade alone, but its session must match its
  provider's current access portal. If only the portal moves, the run's owner signs in there again. A change of the
  provider's region, or of its pinned account or role, can still refuse the run's next credential read (rc.1).
- **A request that needs an audit record is sent only once the record is kept** (rc.1): one with an added credential, a
  method other than GET, HEAD or OPTIONS, an approval, or a tunnel the proxy cannot read. When the record cannot be kept
  within 5 seconds the proxy answers `503`. It applies to runs the server starts itself with this release's proxy image.
- **A newly generated age key is a hybrid post-quantum key** (rc.1). An existing X25519 key is still read.
- **Split-role installs** (`WARDYN_PG_MIGRATE_DSN` set): the rc.1 and rc.2 sections name the grant for each of the nine
  tables the 0.12 migrations add. From 0.11.0 or 0.11.1, also check the grant on
  `service_token_notifications` that the 0.11.2 section names.

### Going back to 0.11.x

Migrations are forward-only, so the supported way back is to restore the dump taken before the upgrade. First:

- End every live 0.12 run, and end and delete every child run (rc.1, rc.2).
- Remove every co-sponsor, and delete `api_runs` trusts and wait 15 minutes (rc.1).
- Switch each model provider grant that uses `private_key_jwt` back to a client secret, at the identity provider too
  (rc.1).
- Azure Key Vault store: the dump can name Key Vault secrets that a save under 0.12 replaced and soft-deleted, token
  renewals included. Recover those names in Key Vault before you restore, then verify each credential and save again any
  that fails. See "Upgrading to 0.12.0: Key Vault pinned versions" in docs/OPERATIONS.md (rc.3).
- No release before 0.12 reads a hybrid age key. If you rotated to one, restore the pre-upgrade dump together
  with the key file that was in use when it was taken (rc.1), and keep both. `-rotate-age-key` now refuses to replace an
  identity while an earlier rotation's `.bak` exists, and refuses a key file with more than one content line (rc.5).

### Defaults changed by this upgrade

- **An AWS sign-in runs in `wardynd`, with no sign-in sandbox** (rc.1). `wardynd` must reach
  `oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com`. Set `WARDYN_AWS_SIGNIN=sandbox` for the sign-in
  sandbox; that value is removed in 0.13.0.
- **The `wardyn_groundtruth_*_total` counters are one series per node** (rc.1). Use the new `_live` gauges for
  the sum over nodes that beat in the last 24 hours, or `sum by (…)` over the counters, which list a node for up to 7
  days after its last beat.
- **A person's own MCP server's tools are named `mcp__own-<name>__<tool>`** in runs created after the upgrade (rc.1).
  Change that person's rules and walls that use the old name.
- **A run fails to start, and a revive is refused, when its site's upstream proxy cannot be resolved** (rc.1, corrected
  in rc.2). The setting or its secret must hold an `http://` URL with a host; the port defaults to 80. A No network run
  and a run on a person's runner skip the setting.

### Security fixes since 0.12.0-rc.5

- **A desktop with sign-in configured no longer starts on the published demo admin token.** The desktop launcher now refuses to start it until `/etc/wardyn/secret.env` is present and the `WARDYN_ADMIN_TOKEN` in force has at least 32 bytes and is not the demo token, as it already did in member mode. Set the token before you upgrade such a desktop: until then a stack that is already running keeps its previous settings, and the launcher cannot update it.
- A desktop whose screen must be recorded is now closed when the recorder cannot follow it. Before, some connections went on unrecorded. That includes a desktop that offers two security types or speaks an older RFB version. A recording that stopped before its first frame now gets a `desktop.recording.write` row with outcome `failure`. A recording still keeps at most 32 MiB of screen data while the session goes on; the row now says `truncated` when later frames were left out.
- A `deny`, `hold` or `approve_each` host rule now also matches its path when a character is written escaped, such as `/%24batch` for `/$batch`. Before, such a spelling could pass the rule. `allow` rules still match as written.
- A Linux VM's shared folders and sign-in store are never mounted through a symbolic link; such a path is refused.
- On Windows, `wardyn sync` now refuses to pull a path that looks like a short file name, such as `GIT~1`, unless the folder lists that exact name.
- The `git_credential` check in `examples/workspaces/probes.sh` no longer prints the Git token the helper returns. If you ran it on a run that could mint one, treat saved output as holding a token.

### Fixed since 0.12.0-rc.5

- `wardyn sync` no longer deletes or renames a sandbox file that it only pulled, when its laptop copy is deleted or renamed. The sandbox's original stays. A file whose sync state an earlier release saved is treated the same way until the sync sends it again.
- `wardyn sync` now keeps its state for each pair of directories. Before, syncing a second pair on one run dropped the first pair's state, and the next sync of the first pair could overwrite a sandbox edit without listing a conflict. The state an earlier release saved is taken over.
- A file sent to the sandbox by `wardyn sync` or a folder runner is now written beside the old copy and renamed into place once complete. Before, an upload cut off midway left a truncated file in place of the sandbox's copy. If the sync finds, just before it replaces the sandbox's copy, that the copy changed since the pass began, it keeps it and lists a conflict. The `rename_requests` count of an `ssh.sync.transfer` audit row now includes one for each file sent.
- When a run ends and its folder is brought back, a conflict copy that an earlier try saved and recorded is no longer downloaded again. Before, those downloads could use up the size limit of each try, and the remaining changes were given up.
- When both sides changed a file to the same size, bringing the folder back now reads the sandbox's copy once, not twice. Before, a file over half the transfer limit could never be kept, and the remaining changes were given up.
- `wardyn runner upgrade` no longer installs a service for a runner set up with `--no-service`. It is refused, with the steps to upgrade it by hand.
- On Linux, `wardyn-runnerd setup` and `wardyn runner upgrade` now stop the running service only once the new runner is in place. Before, a failure while copying it, such as a full disk, left the runner stopped. An upgrade to 0.12.0-rc.5 or earlier still stops it first.
- `wardyn login` and `wardyn whoami` no longer suggest upgrading a runner that belongs to another organisation.
- A waiting run whose check hangs no longer keeps the runs behind it from starting, and the queue's sweep now reports the timeout.
- A run stopped because Wardyn could not confirm that its agent started, or could not track it, no longer says to start it again at once. It says to check what the run did first, because the agent may have begun its work.
- Kubernetes: the quota and node-size checks now match a run that has extra containers with their own pods and a browser policy or delivered secrets. The pod's startup checks are sized as the agent, not as the whole run.
- A VM forked from another run, or started again on its own disk, can start its agent.
- A run whose proxy is replaced keeps the model tokens recorded while the new proxy's image was pulled. A call that finishes while the proxy itself is swapped can still be missed in the run's token budget.
- A shared token budget check asked for while another one runs is no longer dropped.
- A run's live output now reports a restart even when no more output follows it.
- With several server replicas, choosing an AWS account and role works on any of them.
- While scheduled runs are off, the queue's sweep now ends a booked run whose time has come with that reason, also when its pool is full.
- The Files view now tries the primary repository's recorded clone folder first, a custom folder included.
- `wardyn run --local-folder` with a repeated `--idempotency-key` no longer syncs the folder again. When the existing run has ended, it reports that run's outcome, without `--wait` too. When a live run's first sync cannot be confirmed, it stops and names the `wardyn sync` command to run.
- The `wardyn sync` commands that `wardyn run --local-folder` prints now include the directory from `--local-folder-remote-dir`, and quote paths that hold spaces.
- `wardyn run get --json` now prints everything the server answers, including adoption, agents and sync rules. The Go client gains `GetRunDetail`.
- `wardyn run` now refuses `--input` with `--idempotency-key` before it uploads anything.
- `wardyn runner install` now finishes a runner setup that stopped part way or whose runner never connected. Before, it could answer that there was nothing to do. `wardyn runner upgrade` still upgrades such a runner when its service is installed, and says that the setup is unfinished. Running `install` again uses the pool and default first asked for when the setup had recorded them; after a failed download, or a setup by an earlier CLI, give them again.
- Devcontainer builds work on the desktop tier again. Its build registry listens on `127.0.0.1:5010`; `WARDYN_REGISTRY_PORT` changes the port.
- The desktop launcher now accepts `export` and simple single-line quoted values in its settings files. It refuses a value that needs Compose's expansion in a setting it checks. A desktop install with Docker stopped says that it is incomplete, and the scheduled job finishes it.
- Desktop: when `install.sh` and the scheduled job create the device's `age.key` at the same time, the first key saved is kept and both use it. Before, the second replaced the first, and secrets already stored could not be read again. Nothing already at that name is overwritten; an empty file there must be removed by hand.
- Workloads: a spec changed again while its queued replacement was still starting could end the serving run before anything had replaced it. When the newest replacement also waits in a queue, the serving run now stays until it runs, unless it holds a slot in that replacement's pool.
- The workload sweep could end a serving run whose replacement had just been queued. It now checks again that the end is still due.
- When a second queued replacement was refused, the refusal was recorded for the earlier spec and the console kept showing Queued. It is now recorded for the spec that was refused.
- With the `fs` recording store, a recording saved while its run was being erased could fail with a file error instead of the erased answer. No erased recording was kept.
- A `mac_disk` home staged without its disk image, or with an empty one, now makes `wardynd -recovery-rehearse` report `incomplete`. Before, it could pass. Before you retire a Mac, look for each named image in an older set yourself if this release cannot rehearse it.
- An `install.sh` upgrade that is interrupted while it replaces files or pulls images puts `.env` and `docker-compose.yaml` back. Exported keys and custom image rows are kept.
- `build-desktop-package.sh --rpm` works without `dpkg-deb`, and fails when no package was built.
- Console: the Egress redirection tab no longer saves before the site configuration has loaded, which could replace the stored rows.
- Console: a repeating schedule shows the time its first run really starts when the clocks skip that hour.
- Console: Review no longer says a pool is at its limit when it has free slots, and another unit chosen under Run in no longer shows the home unit's limits.
- Console: a run document and Save as template no longer include settings the server refuses, and say what was left out. Editing a document keeps the launch choices it cannot hold. A template of a background run with several agents saves, and keeps one agent and its task.
- Console: Fleet capacity counts every kind of runner, says caps for Docker and reservations for Kubernetes, and says that a kept run still holds its share. The user view shows sponsored runs that wait on their owner.
- Console: the audit log words Git transfers, call ends, reservations and failed starts, stops and builds by the outcome recorded. A sandbox stop that failed says that the sandbox may still be running.
- Console: cancelling a scheduled run that is past its time no longer ends it when it has started meanwhile.

### Corrections to the 0.12.0-rc.5 notes

- Correction to the 0.12.0-rc.5 notes on the console's recording preview: the 8 MiB limit applies to terminal recordings only. Desktop playback reads the full recording.

### Known issues

- The agent images are built from Debian trixie and are expected to carry the HIGH CVEs with no fixed Debian version that
  the 0.11.0 agent image scan reported in git, libexpat1, libacl1, libattr1 and libsasl2-2 (rc.2). The wardynd,
  wardyn-proxy and wardyn-runnerd images do not contain git.
- The 0.10 line is end of life. Upgrade to 0.11.2 or later.

## [0.12.0-rc.5] — 2026-12-22

### Before you upgrade

- **Helm chart: from 0.11.3, or from 0.12.0-rc.1 through rc.4, the generated cluster-scoped names change on upgrade.** The admission policies and bindings, the warm-pool PriorityClass, and the RuntimeClass ClusterRole and binding are now named `<namespace>-<fullname>-<hash>-<suffix>`, where `<hash>` is the first 8 characters of the SHA-256 of `<namespace>/<fullname>`, and `WARDYN_K8S_ADOPTION_POLICY_PREFIX` and the ClusterRole's `resourceNames` follow. Namespace `a-b` with release `c` and namespace `a` with release `b-c` used to render the same names. A name you set in `k8s.warmPoolPriorityClass.name` keeps that name. Before upgrading, save the release's cluster-scoped object list from `helm get manifest`, and compare it with the new one afterwards. See the chart README's upgrade note.

- **Boot refusals.** `wardynd` now refuses to boot on a negative `WARDYN_API_TOKEN_MAX_TTL` or `WARDYN_ROLE_STAMP_TTL`, on an OTLP audit-sink header that `net/http` would refuse, and on a `WARDYN_REGISTRY_ACR_IDENTITY_HOSTS` registry name with any character but letters and digits (plus a domain name label's one `-<hash>`). Check these settings first.
- **Policies.** A policy that names `github-app-id` or `github-app-key` in a secret grant or an `api_key` grant, or a `read_refs` entry whose intermediate component starts with a dot or ends in `.lock`, is now refused. Fix any such policy first.
- **Held approvals.** A service identity resume held before this release goes stale when the suspension names who made it, and must be proposed again.
- **Run budgets.** Migration `0715_run_tree_ledger_reconcile` raises each run tree's model token ledger to the usage its runs keep, so a tree near its budget can be at or over it after the upgrade, and its runs are then treated as any tree's over budget. Save a database dump before the upgrade: the supported rollback is to restore it. An rc.4 server refuses to boot on a database that records 0715, as for any newer migration; `WARDYN_ALLOW_UNKNOWN_MIGRATIONS` is an unsupported break-glass override of that refusal.
- **Runs with a client or environment.** While a server older than 0.12.0-rc.1 is connected to the database, as during a rolling upgrade from 0.11.3, or a session under the server's own database login without a recognised Wardyn server or subcommand label has no name, one that cannot be read, or one with `wardyn` in it, a run created with `client` or `environment` is refused with `503` `run_context_peer_too_old`. Finish the upgrade before relying on them.
- **Key rotation.** `wardynd -rotate-age-key` now refuses to replace an existing identity while an earlier rotation's rollback key exists.

### Added

- `POST /api/v1/people/{principal}/tokens/revoke` revokes every API token one person owns, for offboarding or account deletion. An admin or security admin may call it, with an optional `reason` of at most 512 characters, and the Go SDK calls it as `RevokePersonAPITokens`. When the person's tokens cannot be listed at first, it answers a plain `500` and writes no row. Once they are listed, it answers `200` with `principal`, the `revoked` token ids, `revoked_count`, `already_revoked_count` and `live_after` when none of the person's tokens is left unrevoked. A revoke error, a failed read-back or a token still left answers `500` `token_revoke_unfinished` with the ids revoked so far, and call it again to retry any tokens still live. Each revoked token gets its own `token.revoke` row, and one `token.revoke_all` row counts the call. Under `WARDYN_AUDIT_SEAL=full` that row's target, the person's principal, is stored as `subject:<uuid>` when the person has an identity row, as `person.token.create`'s is.

### Security

- The CLI now makes terminal control characters in text another party wrote harmless before printing it: certificate subjects and issuers in `wardyn ca add`, `ca list`, `ca verify` and the unknown-authority hint, and the requested host in `wardyn approval list` and `approval get`. An ordinary name or host prints unchanged.
- `wardyn assistant` now warns, as the root bearer already did, when it sends its own token over plain `http://` to a remote host. Runner setup and upgrade in the CLI also no longer pass the assistant token to the `wardyn-runnerd` they start.
- A run's SSH agent in the run proxy is now closed after the start-up clones on every start path: the AWS sign-in launcher and the base image's exec tasks that name no repository or start folder. Before, a run with an `ssh_key` grant kept the agent serving sign-in for the whole run on those paths.
- The egress proxy now refuses with `400`, before any decision, a request whose target port is not 1 to 65535. Before, such a port reached the port-keyed policy entries and, with an upstream proxy set, the `CONNECT` line sent to it.
- `wardyn support-bundle` now redacts more credential shapes in the compose file: names ending in `PASS`, `PWD`, `ACCESSKEY` or `ACCOUNTKEY`, an `AccountKey` or `SharedAccessKey` in a connection string, and any URL that carries user information.
- A `dry_run` key written with a JSON escape is now removed from audit rows recorded outside a dry run, as the plain spelling already was, so a later recorder that re-encodes the data cannot turn it into the real marker.
- Audit chain verification now requires the chained event that a retention drop writes alongside its drop anchor, naming the anchor's partition and last sequence number. An anchor row alone no longer accounts for missing history.
- Audit receipt verification now requires the first row's `prev_hash` to be absent or a 64-character lowercase hex row hash. Before, a value of another shape was not checked. A masked row that carries the JSON-escaped masking placeholder is now recognised as masked, not as a policy digest mismatch.
- The broker now masks a minted token or `known_hosts` value in a run's output in the other forms it can print, such as without its trailing line break, with CR LF, or a line at a time, as the env and file secret paths already did.
- `status.json` of `wardyn-runnerd` now has every known proxy credential removed from a link error before it is written, as the offline summary already did. Before, only a URL's user name and password were removed.
- The runner stream now answers an id with no registration, or one bound to another organisation URL, with the same `HELLO` and the same refusal of its authentication as a registered id, and checks the organisation binding once the key is proved. A caller without the key can no longer tell registered ids apart.
- The Helm chart's ssh and UI-sandbox ingress rule now removes run pods from a catch-all same-namespace peer however the empty selector is written, such as `{matchLabels: {}}` or `{matchExpressions: []}`. Before, only a literal `podSelector: {}` was recognised and any other empty selector admitted run pods to both gateways.
- The places that resolve a secret name to its value (`env_secret`, `file_secret`, `llm_inspection`, and the runner-resident `git_pat` and `ssh_key`) now refuse `github-app-id` and `github-app-key`, as the broker's mints already do, and so do an `api_key` grant and the policy check of each of these grants, so the GitHub App private key is never handed to a run.
- `wardyn-rec` now ignores `-out-dir` when `-upload-url` is set, as its documentation says, so no command line can put an unmasked copy of a recording in the shared directory beside the masked upload.
- The product Dockerfiles no longer declare `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` as build args. Docker predefines them and leaves them out of the image history only while a Dockerfile does not declare them, so a declaration could record a credentialed proxy URL there. The Makefile still passes them, and the Dockerfiles read them with an empty default so a build that names no proxy still runs. The corporate image authoring page now tells authors to leave them undeclared.
- `wardyn-tetragon-ingest` in the guest now treats an event whose binary is under the sensor's own directory as the sensor's own only when Tetragon reports the process as uid 0. Any other process there is audited as the run's. Before, every such event was dropped without a count.
- The tool gate now shows the approver the command read from the exact `command` key of a Bash call. Before, a `Command` key could win, so the approval could show a different command from the one the harness runs.
- On macOS, the Colima and Rancher Desktop setup scripts now download `runsc` and its shim into a temporary directory, check both against the published sha512, and move them into `/usr/local/bin` only once they pass. The Kata plan and script now say that the Kata archive has no digest check and is trusted on TLS alone.
- On macOS, the package scripts now use the system PATH and ignore the test-only tool-path override. `postinstall` does not start the managed agent when a test root is set. The CLI links use `ln -sfn` and skip a real directory with a message. Before, an existing link to a directory made the root script write the new link inside it.
- The release workflow now gives the runner package job the Apple signing and notary secrets only through the tag-only `release` environment, which the job names only on a real release tag run. A rehearsal or a branch run builds an unsigned package.
- `install.sh` no longer re-enables the SSH gateway on upgrade when an operator commented out `WARDYN_SSH_LISTEN`; a commented-out line now counts as the operator's choice.
- `install.sh` now checks the admin-token mint on its own line. Before, when bash ran it, a failed second key mint did not stop it and the digest of the empty string was written to `.env` as the admin token.
- The corporate proxy relay recipes now pass `--listen-addr` with the host-gateway address and say what the default does: `wardyn setup proxy-relay` listens on `0.0.0.0` with no authentication, which exposes a loopback-only corporate proxy on every interface of the host.
- The demo script now creates its long-lived model token file owner-only, and its act-5 check matches the verifier: a correctly approved hold writes no `egress.hold` row.
- A live egress edit that denies a declared extra container's name and port now applies to requests to that container. Before, the proxy answered them before reading the policy, so the deny was confirmed but not enforced.
- The content scan now finds a hybrid post-quantum age key written in lower case, and refuses and masks it as it does the upper-case form.

### Fixed

- A failed re-read of an assistant session after it ended lazily, an expired file fetch or a finished run, now answers `404` when the session is gone and `500` otherwise, as the first read does. Before, the caller was handed a session that read as live.
- `wardyn-runnerd` keeps its local attach socket accepting after a transient accept error, such as running out of file descriptors, instead of leaving local attach dead until a restart. It also syncs a file to disk before setup renames it into place, so a power loss cannot leave a truncated runner binary or settings file.
- The CLI now removes the temporary directory that the macOS Colima and Rancher Desktop `runsc` scripts download into, whether a script finished or stopped early.
- A run-create refusal, a run input upload, a recording or audit partition read or an event-stream open that fails now keeps the refusal's reason and policy when the body is longer than 2 KiB. A body over the cap no longer shows truncated JSON in place of the server's message.
- The audit sinks' OTLP header check at boot now refuses every header `net/http` would refuse, such as a name that is not an HTTP token or a value with a control character. Before, such a header passed boot and then failed every request, dropping every batch.
- `ListGovernanceChangesPage` in the Go client returns the truncation signal that the server sends in `X-Wardyn-Truncated`, and `wardyn governance changes list` warns on stderr when the list was cut, saying older changes may be missing and how many were returned. Before, a cut list read as complete.
- `wardyn runner set` now validates the merged limits before writing them on self-hosted and remote runners. Invalid limits can still require a lookup.
- Run lookups for audit correlation and trace ids now pause for five seconds, for every run, after one fails. Events in that pause go out without the ids and cached runs keep theirs, so a store outage no longer makes each run-scoped audit row wait several seconds.
- The webhook and syslog audit sinks now log a full queue at most once a minute per sink, with the running drop count. Every drop is still counted in the drops metric.
- `wardyn runner` lookups by pool name now refuse with a request for the pool id when the pool list cannot be read to its end, instead of resolving the name from the pages read so far. Runner lookups also keep an expired-sign-in or rate-limit error, where every 4xx was treated as an empty list; only a `403` and a `404` from a server without the list are dropped.
- The CLI no longer prints nothing for a held kubectl write whose details cannot be read: `wardyn approval get` now says so.
- The audit coalescer now writes a repeat of a denial in full until the first row has landed, and a failed first write always closes its window. Before, a summary could count a row that was never recorded.
- A row held in the audit spool under the pending key, which is not yet in the shared audit table, now answers an error that says no store write was attempted and still matches `audit.ErrSpooled`. The sealing recorder no longer answers nil for it, and a batch holding such a row reports the same.
- The recording retention sweep now writes its `recording.retention.sweep` row on a context that outlives the leader term, so a term that ends mid-sweep no longer loses the row while the recordings stay deleted.
- `wardynd` no longer refuses a `-metrics-listen` address because it equals `-internal-listen` when that listener does not bind, as with a loopback `http://` `-control-plane-url`.
- The single-use exchange and sign-in records are now pruned by the server's clock, not the database clock. Before, a database clock running ahead could drop a record whose token would still be accepted.
- The sign-in pane of the AWS SSO image now waits for prep for as long as the idle process runs, as the attach shell does, instead of giving up after 300 seconds and skipping the sign-in.
- Rotating the gateway identity key now builds the client CA's rotation first and writes it last. Before, a CA that was refused left the signing key already rotated, and a re-run rotated it again and dropped the key before it from the published set.
- `wardyn governance set` now writes the trimmed `--reason` and `--ticket` it checked, and runs the server's check on them before the apply. Before, padding or a refused note could fail the command after the changes were already pending. In `admins` and `deciders` commands, a governance unit argument now matches an id before a name.
- `wardyn-mcp-host` no longer lets a POST waiting to write hold every later POST when the server stops reading its stdin: a waiting POST now fails on its own deadline, and a request that has already ended starts no write.
- Direct role-mapping upserts and deletes now run on one transaction that holds the map's lock and read the map again, and answer `409` `governance_change_stale` with nothing written when the map is no longer the one the guards judged. Two concurrent writes can no longer remove every admin-granting row together.
- `wardyn runner upgrade` and a rerun of install now read the runner's `org_url` and `state_dir` from `runnerd.json` first, and fall back to the older environment file and LaunchAgent. Before, a runner set up by a current release was found to have no organisation and the command stopped. A release candidate such as `0.9.9-rc.1` is also read correctly when choosing `--org-ca-file`.
- `wardyn-rec` keeps the agent's exit code when there is nothing to deliver, forwards a `SIGTERM` or `SIGHUP` to the agent on the plain-log path so the log is still delivered, sends the recording upload straight to the run proxy instead of through `HTTP_PROXY`, and quotes a word holding `=` in the recorded command so both paths run the same command.
- The Go client and CLI now read a `Retry-After` given as an HTTP date in the run-create retry and `wardyn audit receipt --wait`, and the Key Vault secret store does too. The receipt wait also pauses at least one second between tries. Before, both used their default wait for a date.
- The Go client now re-exports every approval and grant kind, including `credential_reauth`, `human_takeover`, `file_download` and `file_secret`, so a caller that receives one can name it.
- A slow watcher pass that fails on a transient store error is now retried on the next tick, and only that pass reruns. A pass that panics also stays owed. Before, a failed pass waited a whole grace period before it ran again.
- An approval rule's preset names are now stored trimmed. Before, a name saved with surrounding space was accepted but never matched, leaving every approval it was written for pending.
- A row whose address is on a `*.dev.azure.com` service subdomain is now taken for Azure DevOps Services, not an Azure DevOps Server collection, so its own token is no longer pinned to the wrong host.
- A rotated Entra refresh token is now stored before the response's granted scope is judged. Before, a redemption that named no scope left the presented token spent and the person had to sign in again; the response is still refused as unusable.
- A person's own-token paste, removal, refusal stamp and credential erase now take a lock for that owner, not one for the whole server, so a stalled secret-store call no longer holds back every other person's own-token writes.
- The AWS SSO refused and spent mark reads now end after five seconds as a failed read, not marked for that call and never memoized, instead of holding the caller until shutdown. The pinned-account check in `wardyn-aws-sso` now reads only a `403` as not entitled; any other failure says the portal could not be reached and to sign in again.
- When the server closes a credential approval because the policy changed, and asking again fails or returns no token, git now sees the policy change and what the second request answered, not that the run had ended.
- `wardyn-tetragon-ingest` now reads Docker events lines up to 1 MiB, where 64 KiB used to stop the watch, and ends and re-attaches the watch on a longer line. It also reads an export file that appears after start from its start, and queues a dropped blind-run `kernel.sensor.bypass` row again on each heartbeat until one is delivered.
- The agent-base launcher, which the VS Code and noVNC images inherit, now writes the AWS, Azure CLI and kubectl configuration that dispatch delivers on the `--idle` and exec paths. The harnesses image's launcher now passes `--at-pause` through to the start harness, and carries the Java trust-store builder marker, so a stopped pause records its conversation and an early JVM tool waits for the trust store.
- `wardyn-signin` now names a shared login file that the agent browser refuses, once per version of the file and without its cookies, instead of leaving the browser signed out silently.
- `wardyn-vm-image` now extracts the kernel and initrd as regular files, so a link entry no longer resolves to a different file on the host than QEMU saw, and an empty result is refused with a message naming the link.
- The Helm render-time sso-only refusals now read `WARDYN_SSO_ONLY` the way `wardynd` does, so `1`, `yes` and `on` count as true. Before, such a value with an admin token rendered clean and the pod then crash-looped at boot.
- The k8s runner now reads an existing extra NetworkPolicy by listing it by name, because the runs-namespace Role grants `list` but no `get` on `networkpolicies`. Before, a second ensure was refused under the chart's Role and the run never started.
- The compose file now lets an explicitly empty `WARDYN_OIDC_CLIENT_SECRET` reach `wardynd`, so a public or native app registration can sign in; unset still keeps the demo secret. The desktop SSO envelopes also now clear `WARDYN_OIDC_EMAIL_DOMAINS`, so the demo's `wardyn.local` allowlist no longer refuses every sign-in.
- The desktop launcher now refuses an empty `age.key`, reads a literal, single-line `wardynd` image pin written as `KEY=...`, `export KEY=...`, `KEY = ...` or `KEY: ...` and no longer exports `:latest` over it, and refuses a pin value that compose would expand, such as one with `$`, and lets only the timer schedule a converge on Linux. `deploy/desktop/install.sh` refuses an install path the init units cannot carry, such as one with a space, `#` or `&`.
- `install.sh` now takes the installed version for the downgrade refusal from the `wardynd` image pin when the `.env` header is gone, restores `.env` and the compose file when an upgrade's image pull fails, and keeps the agent image map when its `.env` line ends in a comment. Its pull step now says images are pulled by tag and that it verifies no signature.
- `deploy/kind/quickstart.sh` now reports a kind network with no IPv4 subnet instead of exiting silently, and removes the temporary kind config it renders for a non-default host port.
- The runner `install.sh --uninstall` now names what it leaves behind: the proxy credential file and the unit's drop-in on Linux, and the package's LaunchAgent that starts the runner again at the next login on macOS.
- `wardyn-runnerd` now records three more `serve` start refusals in `status.json`: a missing runtime, an unusable CA bundle for the organisation connection and a rejected client config, so `status` and `doctor` show the reason.
- The tool gate now cuts a long summary so that its truncation marker fits inside the cap and no UTF-8 character is split, so the summary reaches the approval whole.
- The release workflow now compares the pushed tag with the tree's version before any job writes, and publishes the Helm charts only after the image jobs, so a mismatched tag no longer publishes and signs images and a chart cannot name image tags that do not exist. The runner package step now fails when a signed package does not verify.
- `wardyn session revoke --all` and `--sub` now say in their flag help and success lines that API tokens are revoked as well, and `--all` that the caller's own token is among them. The CLI's cleartext warning and `--token` help now say bearer token, not admin token. `wardyn ca verify` no longer asserts interception for a chain that verifies only through a private CA added with `wardyn ca add`, and names both readings.
- The help of `wardyn site-config set` now names the parts it leaves as stored (integrations, `runners.enabled`, `onboarding_completed_at`, the egress baseline and the recording level) and says which warn only when they differ. `wardyn secret list --shared --json` help names the `items` array, and `wardyn run ssh` help says the gateway host key is taken from `/healthz` before every connection. `wardyn drive reclaim` now keeps a refusal's reason and policy.
- The usage text of `-allow-plaintext-listen` now says it also allows a non-loopback `http://` organisation URL, that of `-oidc-role-map` says what an empty map does when an operator list is set, and that of `-age-key` says the generated key's secret is never logged, so stored secrets are lost on restart.
- The key-rotation runbook now says which checks apply to an existing key file, that `-rotate-age-key` records its `secret.rekey` row on a best-effort basis, with outcome failure if the store rewrap returns an error and a failed write only logged, and names the two new refusals. ENV.md now says `WARDYN_LISTEN_ALLOW_PLAINTEXT` also lets a non-loopback `http://` `WARDYN_ORG_URL` boot, and that a negative `WARDYN_API_TOKEN_MAX_TTL` or `WARDYN_ROLE_STAMP_TTL` refuses boot.
- The Workloads screen in the console now drops a list answer that is no longer the newest read, so an older list landing last no longer stays on screen. The Azure DevOps sign-in banner no longer fails to render for a reason name such as `__proto__`; an unknown reason reads as the `exchange_failed` sentence.
- The SDK guide now says a `Deny` or `Approve` with no options sends no `decision_scope`, so the server picks it by approval kind and an omitted scope holds for the rest of the run only for an egress approval. It also lists `ListGovernanceChangesPage` and `ListRunnerPoolsAfter` (the latter pages the unfiltered pool list), the `governance_change_stale` refusal on role-mapping writes, the reason-coverage scope and the retired inject-off reason, and says the three pre-0.8 route paths are still mounted.
- Documentation now matches the code on: the scripted access page's SSH channel cap (the default is 8, and a ninth simultaneous use of the shared budget is refused); the `ssh_key` grant, where the proxy holds the key and no copy is placed in the sandbox; the Azure DevOps contribution template, which asks for `pr_create` only; the environment-build page, which always builds the default branch and lists `git://` as having no encryption or authentication; the network-allowlist page, which now lists the AWS sign-in hosts, the own-GitHub-token call and the image registries; and the Azure Entra SSO runbook, whose scripts run `az`, `kubectl`, `helm`, `kind` and `docker`.
- Documentation now matches the code on: which credential and tool-call approvals a run owner can decide on the offboarding page and the `http://` detector warning; the AI gateway's model-token and calls-per-minute caps; an API token answering as its stamped user type and the CLI sign-in wording on the API tokens page; the default role accepting a user type id; runners carrying confirmed labels; the governance four-eyes bypass writing `governance.change.bypass`; the macOS profile template's `DriveRoot` key and six locked settings; the UI sandbox images and launchers; and AWS CLI verification being skipped for a host-staged installer.
- The threat model, security pages and post-quantum page now state what the code does: cloud STS federation is refused under every identity provider, VM desktop sign-ins are listed, an empty `github_token` repository list mints nothing, the runner organisation session does not require a hybrid key exchange, and a governance profile can cap a run's model tokens and calls per minute. The desktop page now says the member-mode boot check does not refuse the override that makes every signed-in person an admin.
- On a macOS package upgrade whose VM ledger step fails, the managed agent that `preinstall` stopped is now started again before the script exits 1, so a failed ledger no longer leaves it down.
- A tree's model token ledger now counts the tokens its first run spent before the ledger existed together with what its runs spent since. Migration `0715_run_tree_ledger_reconcile` raises each ledger that 0.12.0-rc.1 to rc.4 made to the usage its tree's runs keep, counting each call once and never lowering a ledger; a ledger made later, or a child run's start, counts that usage the same way.
- A run created with `client` or `environment`, or a child run that inherits them, is refused with `503` `run_context_peer_too_old` and `Retry-After: 60` while a server older than 0.12.0-rc.1, or a session under the server's own database login without a recognised Wardyn server or subcommand label whose name is missing, cannot be read or has `wardyn` in it, is connected to the database, since that release does not erase them, and with `503` `run_context_peers_unreadable` while the connected servers' releases cannot be read. A run that carries neither is not affected.
- When run creation wraps a workspace's saved base image, the `run.build` success row now names the saved image as its failure rows do, instead of the reference, and leaves out the build record while keeping its `record_sha256`.
- In the console's Sign out everywhere dialog, a service identity whose suspension failed and whose state could not be read back now shows "Suspension unconfirmed", and the summary counts how many could not be confirmed either way. Before, it read as not suspended. When the signed-in person changes while a suspension batch runs, the dialog sends no further suspension requests and closes without showing a batch result.
- A run whose recording level could not be stored now fails at dispatch, as a failed off decision already does. Before, it started and its screen and action recording was lost.
- Erasing a person's recordings now also removes the recording line that a failed run's model-access hint quotes; the hint then says the run's recording is being erased or has been erased. Two overlapping recordings erasures that mark the same run now take turns instead of one failing as a deadlock.
- A desktop recording held while the shared sign-in re-read was in flight no longer stays paused after that read answered unpaused: the hold and the release are applied in read order.
- A service identity suspension now ends only the runs it captured when it committed, and another listed run only while the identity is still under that same suspension. Before, a run admitted after an earlier resume could be ended as the suspension's. When the identity cannot be read, a run the suspension did not capture is left and reported as left. A sponsor hand-over likewise ends only the runs it captured, so a run the incoming sponsor admits afterwards goes on.
- A held change that resumes a service identity now goes stale when another person takes over the suspension after the proposal, so its approval no longer undoes that person's suspension. A resume held before this release goes stale when the suspension names who made it, and must then be proposed again.
- Two overlapping suspensions of one person, through the portal or SCIM, now record one suspend latency sample and publish one session-cache notice: the one that finds the person already deactivated cuts nothing.
- With several device certificate chains presented, an MDM renewal refused because a revocation check could not be made now names that check, not the sentence of the last chain judged.
- On Kubernetes, a proxied extra container's endpoint is now published only once its pod is Ready, and a pod that ends or is replaced meanwhile fails the start. On a dual-stack cluster the endpoint takes the pod's address of its Service's family, so such a pod is no longer refused. The quota fit check at create and at queue promotion now counts each proxied extra as a pod of its own.
- The Kubernetes class canary no longer ends its wait early for a pod that started, got an address or was replaced while its events were read.
- With the Docker runner, a proxy replace whose create and cleanup both failed could leave an unstarted proxy that refused every later replace at that generation. The driver now retries removing its own never-started proxy container before it judges the name, and keeps retrying on later replaces if the removal fails. A replace that cannot inspect its retry's name is now a failed replacement, not read as the old proxy kept.
- A proxy replace now sends the stored config without `llm_laptop_gateways`, which a runner or proxy older than 0.12 refuses. This fixes only that refusal on a replace; it does not change any other check of an older runner's or proxy's capabilities.
- A once approval that released a plain request is no longer spent when the send's reservation is refused: the deny row names the approval, and the unused grant is given back once, as after a failed dial.
- `wardyn run editor`'s Host block on the ticket path now sets `ControlMaster no` and `ControlPath none`, as the other ticket connections do.
- The recovery rehearsal's key fingerprint check now fails when the manifest records an age recipient and `WARDYN_AGE_KEY` is unset. Before, the missing key was not reported.

### Changed

- The checks that refuse an assistant token, the creation or approval of an `api_runs` trust and its token exchange, a provider service grant key, adding a co-sponsor, a co-sponsor minting a token or confirming a trust, or a run's client or environment while an older server may be connected no longer count a client under the server's own database login whose name is plainly not Wardyn's, such as `pg_dump` or `psql`. A backup taken as that login refused them while it ran. A session under that login without a recognised Wardyn server or subcommand label still counts when its name is missing, cannot be read or has `wardyn` in it, in any case: a server before 0.10.2 sets no name, but its connection string or `PGAPPNAME` can.
- The agent-binary staging script now takes an exact `X.Y.Z` version for `claude-code` and, with a manifest checksum set, refuses a release manifest that does not match it.
- `wardynd` now refuses `-rotate-age-key` when a rotation would replace an existing identity while an earlier rotation's rollback key exists, and separately refuses a key file with more than one content line, before the store moves. If the store rewrap returns an error, it now attempts a `secret.rekey` audit row with outcome `failure` and reason `aborted` or `unknown`, as `-rewrap` does.
- `wardynd` now refuses at boot a negative `WARDYN_API_TOKEN_MAX_TTL` or `WARDYN_ROLE_STAMP_TTL`, as it already does for the service token cap and the console session TTL. Before, a negative value booted with no cap and no stamp check while the configuration showed one.
- `wardynd` now logs a warning when `WARDYN_PEER_URL` is not `https://host:port`. Boot still keeps the value. Before, a value without the scheme or a port made every peer dial fail as offline with nothing naming the setting.
- `wardyn runner pool list` now pages with the server's cursor, which `ListRunnerPoolsAfter` in the Go client takes and returns, and takes a new `--cursor` flag. Its truncation warning names the cursor, and in the table output suggests `--all --cursor`, since later pages hold other people's pools. Before, the CLI warned that the server lists no more.
- The runner's systemd user unit no longer carries `After=network-online.target`, which a user manager cannot honour; `serve` already retries an unreachable organisation.
- The Go SDK type `RunWorkload` holds a slice (`Containers`) since 0.12.0-rc.1, so it is no longer comparable: code that compared two values with `==` or used one as a map key no longer compiles. Compare the fields you need, or use `reflect.DeepEqual`.
- The console's recording preview now shows at most the first 8 MiB of a recording, up to the last whole line, with a notice ("Showing the first 8 MiB of this recording. Download it to see all of it."). For a cut-off preview, Download fetches the full recording.
- A run whose `github_token` grants on one repository combine into more `read_refs` entries than one list may hold now fails at dispatch, before any sandbox is made, with `git_read_refs_unrepresentable` and a sentence that names the repository. Before, its proxy refused the config at start and the run failed late with no clear cause.
- A `read_refs` entry whose intermediate component starts with a dot or ends in `.lock` is now refused, as git refuses it. Before, only the last component was checked.
- `WARDYN_REGISTRY_ACR_IDENTITY_HOSTS` now accepts only letters and digits in a registry name at boot, plus the one `-<hash>` a registry with a domain name label scope adds (`<name>-<hash>.azurecr.io`). Before, a name with another character, such as an interior space, passed.
- `wardyn mcp pin` now refuses a `tools` field that is not a JSON array, such as `null`, an object or an empty value, as the proxy does. `[]` is still accepted.

### Corrections to the 0.12.0-rc.1 notes

- Correction to the 0.12.0-rc.1 notes on runner leases for ended runs: a lease is not sent for a run that has ended when its lease is formed. An end that commits after that check does not wait for the send, so a lease can still reach the runner just after its run ended.

### Corrections to the 0.11.3 notes

- Correction to the 0.11.3 notes on the Kubernetes per-class NetworkPolicy canary: the notes said a class is offered only once its canary proves NetworkPolicy enforced. A class stays offered until a finished check refuses new sandboxes, so it is offered before its first check finishes. A create of a sandbox of that class waits for that check and is refused unless the check proves NetworkPolicy enforced on the class's own nodes. With `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` set, a class whose check found it not enforced still starts plain sandboxes; with `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY`, an acknowledged class still does. Neither applies with the agent-sandbox runtime.
- Correction to the 0.11.3 notes on Teams notifications: only a token answer with HTTP status 200 whose body ended after the caller's deadline is a retryable timeout. Other responses keep their HTTP status and a recognised OAuth error code, or unrecognised.

### Corrections to the 0.11.2 notes

- Correction to the 0.11.2 notes on the service identity token expiry warning: the `service_identity.token.expiring` row is not written at a precise time before the token expires. An hourly sweep on the sweeper leader writes it for each token that expires within the window (`WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS`, default 14 days), so it can appear at any point in the window, and a sweep warns at most 500 tokens, soonest expiry first. A token gets no row if it is revoked, already warned or already expired, if its whole lifetime is no longer than the window, or if authentication no longer accepts it: its identity is suspended or retired, it was minted before its sponsor took over, its sponsor is deactivated or purged, or a revocation cut ends it.

## [0.12.0-rc.4] — 2026-12-20

### Fixed

- A recording upload over other bytes already stored for the same part, such as an older, shorter upload over a newer one before the recording is marked final, is still taken, and its `recording.upload` audit row now says so, best effort, with either recording store: `replaced`, with the part's lengths before and after; [AUDIT-ACTIONS.md](docs/AUDIT-ACTIONS.md) says when they are set ([#4758](https://github.com/cjohnstoniv/wardyn/issues/4758)).
- With the `fs` recording store, erasing a whole run now tries to remove the run's empty `<run>.lock` file. Erasing part of a run keeps it, and a later save of the erased run, which is still refused, can create it again ([#4753](https://github.com/cjohnstoniv/wardyn/issues/4753)).
- The `fs` recording store's in-place write, which `wardyn-rec`'s `-out-dir` delivery uses, now counts its bytes as placed only after it has written them all. A write that fails part way can still leave the file truncated. No server upload takes this path, so no audit row changes ([#4756](https://github.com/cjohnstoniv/wardyn/issues/4756)).
- Template lists in the CLI, Go client and console, and governance requests in the Go client, now keep the first occurrence of each ID across pages.
- A run's agent start no longer waits without limit for the database when session recording is off: opening the run's recording fails the start after one minute, as it already did with recording on.
- With the Postgres recording store, the server log's error for a start of a run's agent that could not open the run's recording now tells a database transaction that did not begin, or a lock statement that returned an error, from a lock statement still running when the start's time ran out. Before, a lock statement's error read the same as a wait for the lock, and a transaction that did not begin was not named as the lock step.
- With the `fs` recording store, starting the agent of a run whose recording level is off no longer needs a writable recordings directory: the run's recording is opened without the run's lock file.
- A run on a runner can be revived or resumed again after a start that failed before the server began building the runner's Start. Before, such a failure, for example a lease that could not be sent, a failed read of the run's outage terms, or a runner found disconnected after its lease, left the server's record of that start unused, and every later revive or resume of the run was refused. The server now reads the outage terms before it records the start, judges the run's end again just before it sends the lease, and takes the record back when sending the lease fails or the start fails before its Start is built, unless a stop of the run was queued on its runner meanwhile. A start that fails once its Start is being built still leaves later starts refused, even when that Start was refused before it was sent, since the server does not tell such a failure from one after the runner may have started the agent. So does a server that stops between recording the start and sending the Start, and a take-back that fails, which the server logs, may too ([#4768](https://github.com/cjohnstoniv/wardyn/issues/4768)).
- A revive or resume of a run on a runner that the server refuses because the runner is not connected, no longer claimed or revoked, the run is contained on its runner, was marked lost again, has a runner action still pending or an agent exit whose final output has not all arrived, the run's end or maximum age has passed, or an earlier start of its agent has an unknown outcome no longer lifts the run's recording mark: `GET /runs/{id}/output` keeps `flushed` as it was. The server opens the new cast only after those checks pass and judges them all again before it records the start. A start refused by that second look, or one that fails later, for example when its lease cannot be sent to the runner or the owner's other lease sends keep it waiting too long for its turn or for the run, can still leave `flushed` false with no new cast. If the runner lease check at a revive's agent-start step finds the run's end or maximum age has passed or is too close, the revive answers `revive_max_age` ([#4754](https://github.com/cjohnstoniv/wardyn/issues/4754)).
- The kill time in `wardyn_revocation_seconds{kind="kill"}` no longer counts a person's kill of a run while a child run's stop is still queued on its runner (the runner offline or the stop call timed out); the whole tree must be confirmed stopped first.
- The kill time in `wardyn_revocation_seconds{kind="kill"}` also counts an agent's kill of its child run; its help text and the monitoring page now say so. The page also says the tree wait does not cover a child the kill moved to KILLED before its sandbox reference was stored, or one that ended COMPLETED, FAILED or STOPPED with its sandbox still held ([#4767](https://github.com/cjohnstoniv/wardyn/issues/4767)).
- A member's drive fill that ends its own run, with its sandbox stop still terminating, now starts the same background confirmation as a person's kill, also when another teardown step failed. Before, no confirmation ran; a held sandbox reference waited for a repeat of the kill, or for the next daemon start to try clearing it ([#4767](https://github.com/cjohnstoniv/wardyn/issues/4767)).
- A run that names a prewrapped image as `<repository>:<tag>@sha256:<digest>`, in the run request or as a workspace's saved base image, now finds a ready prewrapped image registered as `<repository>@sha256:<digest>`, and the other way round: the tag is ignored, and another repository or digest is still another image. Where several match, the exact spelling wins, even when it is not ready and another spelling is, then a ready image, then the oldest. When you supply the image in the run request, the not-ready refusal names the registered reference. For a workspace's saved image it names the saved base image and withholds its reference. A workspace keeps the spelling it was saved with, and its launch's image grant is checked against that spelling, as an explicit run's is; a workspace whose base image kind is `prewrapped` must name the registered spelling, and its refusal now says so. When a run is created, a selected prewrapped image that is not ready fails it, even with an image builder wired, whether the image came from the request, an attached workspace or one the run's policy selects. A workspace's image build and its recording runs are unchanged. With no image builder wired, a workspace the run's policy selects still needs the exact registered spelling.
- A request whose bearer has the prefix of a token the server mints (`wdn_`, `wdk_` or `wdg_`) but that no live token matches, because it is unknown, revoked or expired or its owner is suspended or deactivated, is now refused `401` `token_revoked_or_unknown`. Before, it got `admin_token_not_configured` or `invalid_admin_token`, which pointed at the admin token. Every cause gets the same answer; the `auth.fail` row keeps the precise reason where the server has one, such as `service_identity_inactive`. Other bearers keep the admin token's answers, and the CLI reads the new reason as it read the old ones.

### Security

- A `wardyn sync` session under a rule that keeps files in the run, a `data_out` rule other than `allowed`, `deny_pull` or a pull size cap, no longer passes what the sandbox's `sftp-server` writes to stderr on to your computer. Only its checked replies reach you, so an image's own `sftp-server` cannot send file content back on stderr. Wardyn's own messages, such as the size-cap sentence, still reach you. A sync session with none of those rules is unchanged.
- A person's own AWS SSO sign-in is now read only from their own row. Before, a row deleted between the server's check that it existed and its read of the value could be read from the organisation's row of the same name instead. Now such a read finds no sign-in.
- A secret a member adds in New Run to a run with no policy, or to a stored policy that their governance does not clamp as a whole, now takes the limits of the governance grant it falls under: its shorter lifetime, its approval requirement and its own-secret rule, as the same secret in an inline policy does. Before, it kept the one-hour lifetime it was added with and needed no approval, even where the governance grant requires one.
- A service identity's run capped by a sponsor whose governance sets no `desktop` block now takes the desktop defaults as part of the cap: copy out and download are blocked unless the sponsor allows them. Before, a sponsor with no `desktop` block capped no desktop direction, so the service's own `copy_out` or `download` `allowed` stayed. The same holds for a child run, whose parent's current authority is met with its owner's ceiling: a parent with no `desktop` block now counts as the defaults there too.
- With `WARDYN_RECORDING_MOUNT` set, the Docker runner now mounts the shared recordings store only into the agent container of a recorded run that has no run ID, the one case whose cast is delivered there. Before, every agent container got it read-write, including runs that upload their cast and runs that are not recorded, so an agent could write or change other runs' recordings in that store. Starting or reviving an agent without the mount no longer prepares its directory either. A denied host path still fails every sandbox create.
- The desktop launcher, `deploy/desktop/wardyn-desktop.sh`, no longer starts a member-mode stack (`WARDYN_USER_DESKTOP`) without `/etc/wardyn/secret.env`, or with a `WARDYN_ADMIN_TOKEN` that is missing, empty, shorter than 32 bytes or the published demo token. Before, a device whose management had not yet delivered `secret.env` started on the demo admin token, so every local account could act as an administrator. It names what is missing and keeps refusing until the file arrives; `down` still stops the stack. The member-mode check reads `WARDYN_USER_DESKTOP` and `WARDYN_ADMIN_TOKEN` in `wardyn.env` from quoted, commented, `export` and `KEY: value` lines, with spaces around the separator, and refuses a value it cannot read as on or off. Where it reads one of them from `wardyn.env`, it also refuses a line naming it that it cannot parse, and a value with `$` that compose would expand; a single-quoted value is taken literally. The 32 bytes are counted as bytes in any locale.

### Documentation

- A development database that applied the earlier form of migration `0713_run_recording_seals`, whose `run_recording_seals` table has `sealed_at` and no `epoch`, must be recreated: the migration was changed in place before release. A database with `epoch` already has the final form. See docs/OPERATIONS.md.
- Four guide claims now match the code. A service suspend cancels the queued runs it finds, and a resume does not restart them. One watcher pass ends up to 100 orphaned child runs, so a larger backlog takes more ticks. A stop queued on a runner does not make the kill response say `teardown: confirming`; the run's kill row shows it as queued. The outage guide's audit-spool guarantee holds only while the token check and run lookup still answer and the server can verify a proxy image of 0.12.0-rc.1 or later, and a sustained database outage gives a retryable refusal.
- `flushed` on `GET /runs/{id}/output` is never true on `stdout` output that is `incomplete`, which a kill can leave when it cuts the runner's copy of the output short: a complete capture from another replica, or the run's recording, may still replace it. The SDK guide and the streaming output guide now say so, and say to wait for `complete` on a killed run instead.
- Member mode on the desktop does not require `WARDYN_AUDIT_SINKS`. Without it, no audit row goes to a SIEM: an enrolled laptop still forwards its rows to the organisation, and an unenrolled one keeps them only in its own audit table. [DESKTOP.md](docs/DESKTOP.md) now says so.

## [0.12.0-rc.3] — 2026-12-18

### Before you upgrade

- Key Vault store: stop every older replica first, and run `wardynd -reconcile` a day after upgrading. See "Upgrading to 0.12.0: Key Vault pinned versions" in docs/OPERATIONS.md.

### Fixed

- **A Key Vault credential is read from the exact version its save recorded.** Each save records the Key Vault version it wrote in the new column `secrets.pinned_version` (migration `0714_secrets_pinned_version`), and every read of that row fetches that version instead of the newest one. A write attempt that reaches the vault late, after its own save failed or after a later save, is no longer served through the row, and a save whose row update was rolled back does not promote its version. A write whose answer was lost or did not name a version is looked up by its write tag; when it cannot be found, the save fails. After a save, wardynd tries to disable the versions it replaced and any duplicate of its own write: a version it could not disable stays enabled but is never read through the row, the failure is logged, and a later save to the same Key Vault name retries it. When a save reports that whether its row update landed is unknown, the new value may be served. A fresh Key Vault name uses a millisecond timestamp and a random suffix, or advances past the previous generation, and a save that meets a soft-deleted name takes another generation instead of purging it for reuse. The first save under this release of a credential an earlier release saved writes it to a new Key Vault name, then soft-deletes the old name without purging it, even with `WARDYN_AZURE_KV_PURGE=auto`. `kek_id` keeps the form earlier releases read, and a write by an earlier release clears `pinned_version` (#4595).

### Known issues

- An earlier release does not read `secrets.pinned_version`. During a rolling upgrade, or after a return to an earlier release, it reads the newest version of the name: it can be served a write whose save has not committed or was rolled back, and it is refused a credential whose newest version this release disabled. Stop every older replica before upgrading, as the chart's `Recreate` strategy does.
- After restoring a database dump taken before the upgrade, verify every Key Vault credential and save again any that fails. A credential saved since the upgrade (an automatic token renewal counts) points to its old Key Vault name. That name is soft-deleted (recover it in Key Vault to read the value it held before that save), still present, or, after the vault's retention, gone. The value saved since is not served; `wardynd -reconcile` lists it and changes nothing. A boot key refused this way stops wardynd until its old name is recovered.
- A credential not saved since the upgrade is read from the newest version of its name until its first save under this release.

## [0.12.0-rc.2] — 2026-12-16

### Added

- The Docker runner logs one `sandbox start steps` line for each container sandbox it creates or starts again, with the milliseconds of each bring-up step (`image_check`, `network`, `proxy_start`, `agent_create` and the rest), the total, and the step that failed (#4067). Behaviour is unchanged. See [monitoring](docs/operations/monitoring.md#where-a-docker-sandbox-start-spends-its-time).
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0711_recording_erasure_pending` grants `SELECT, INSERT, DELETE` on `recording_erasure_pending` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it a person's recordings erasure cannot record the deletion it still owes.
- **`GET /runs/{id}/output` says when a run's output is final: `flushed`.** It is true once no later upload to the capture the output was read from will change it, so a client can stop polling; a later start of the run's agent, or a new cast from an agent the server did not start, can still replace the output, and turns `flushed` false with an audit row. It says nothing of what the output lacks or of whether the task succeeded: check `truncated`, `incomplete` and `capture_gap` separately, and keep a completion marker of your own in the output when you need proof that the task finished. For output read from the session recording it needs the run's agent image and proxy from this release; with older ones, or when the recorder was stopped before its last upload, it stays false. Once the recorder marks its last upload, a recording upload that would change what the mark covers is refused `409` `recording_sealed`, but for a new cast's part `1`, which replaces the recording; one checked before the server started the run's agent again, and committing while the new cast is open, is refused `409` `recording_superseded`. That new cast's `recording.upload` row carries `late_write`; with the `fs` recording store, one that failed after lifting the mark but before its bytes were in place carries `seal_opened`. Opening the run's cast before a start of its agent is bounded at one minute: a start that waits longer, behind the run's recording lock or the database, fails rather than stalls. The SDK's `RunOutput` carries it as `Flushed`.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0713_run_recording_seals` grants `SELECT, INSERT, UPDATE, DELETE` on `run_recording_seals` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it the upload that marks a recording's last part fails. It also adds the nullable `run_outputs.recording_seal`.

### Changed

- Every single-choice list in the console is now one radio group: the card choices (the Add workspace source and image, the drive backend and home folder, the image "How it runs" choice, the branding name format, the policy mode) and the lists that used the browser's own radio buttons (the barrier choice, the boundary mode and levels, the desktop rules, the elevation and image request pickers, the decider scope, the MCP and secret delivery choices, the node attestation, the computer-folder and file pickers, the runner picker, the key-domain subject). The arrow keys move and select, Tab stops once, and a screen reader announces each list as a radio group. The cards look the same; the plain lists now show the console's own round radio. Pressing Enter on a focused radio no longer submits its form: press the form's button instead. (#3073)
- The providers notice that a save was narrowed now uses the compact notice; the titled refusal of a providers save stays the full size. The 0.12.0-rc.1 notes said both providers save notices used it (#3071).
- The console's error, warning and status boxes in Settings, Setup, New Run, the run pages, Providers, Governance, Drives, the Composer and the sign-in screen are now the same notice, including the governance and permissions notes, with the same wording, links, buttons and screen-reader announcements as before; a test now fails when a new hand-built one appears (#3071).

### Fixed

- **wardynd waits for Postgres at start instead of exiting on the first failed check.** It retries for up to 90 seconds while the database cannot be reached or is still starting, so a database restarting in the same rollout no longer costs a crash and restart. A wrong password, an unknown database or a malformed connection string still stops it at once. The chart's startup probe allows the extra minute.
- The shipped `novnc` desktop serves the port the policy declares for it, and x11vnc no longer listens on TCP 5900 (websockify reaches it through a unix socket). Before, a policy could declare `novnc` on one port and another app, with no `kind`, on 6080; opening the desktop started it on 6080 and the second app then reached it with no clipboard filter. The declared port needs both halves: this server passes it, and this image's launcher binds it. An older launcher (0.12.0-rc.1's or earlier `agent-novnc`, or a derived image carrying its own) keeps serving 6080 and TCP 5900; this image under the 0.12.0-rc.1 server, which passes no port, serves 6080 but no TCP 5900.
- An adopted run whose policy, or whose governance profile, keeps its output in its recording only is refused at create (`422`, `field` `recording_output`) and again at dispatch. It was started, unrecorded.
- The Go SDK's `CreateRun` and `CreateRunWith` create an adopted run with one request and no `Idempotency-Key`, and return its one-time ticket and adoption view in `CreateRunResult.AdoptionTicket` and `CreateRunResult.Adoption`. They sent a key, which the server refuses for an adopted run, and could not return the ticket. A key or `Retry` for an adopted run is refused before any request. `wardyn run --file` with an adopted workload prints the ticket once, `--json` includes `adoption_ticket` and `adoption`, and `--idempotency-key` is refused for it.
- A repeated suspend or retire of a service identity now finishes a run whose kill an earlier attempt applied but could not complete. That run was already marked killed, so the repeat skipped it and answered success while its sandbox stop or credential revocation was still outstanding. The repeat now tears that run down again, and answers `500` until its teardown succeeds. Repeating a hand-over does not: when one reports runs it could not end, suspend the identity, as its error says. The upgrade marks the killed runs an earlier release left unfinished, so the first repeat after it finishes them too. It reads that from a sandbox not confirmed stopped, a revoke still owed, a proxy config left behind or a last `run.kill` row that failed. A mark clears when that identity's runs are next ended (a suspension, retirement or hand-over ends them all; removing a sponsor ends only a run that sponsor started, once the sponsor is deactivated or their session was cut since the run began), and run-history retention keeps a marked run until then. List the marked runs with `SELECT created_by, id, state FROM agent_runs WHERE teardown_owed_at IS NOT NULL`. For a marked `KILLED` run, `POST /runs/{id}/kill` tears it down again without touching the identity's other runs, and answers `500` while a step still fails; it leaves the mark. A marked run that is still live gets its first kill from that call, and one that ended any other way refuses it with `409`. The mark clears when the identity's runs are next ended: suspend a suspended identity again, or `DELETE` a retired one again. Suspending an identity that is still active also ends all its live runs, so do that in a quiet window and resume it after. Until it clears, a mark keeps the run's row from retention, and the identity's next suspension, retirement or hand-over includes the run in its pass: it tears a `KILLED` run down again and clears the mark of one that ended on its own. A run on a revoked runner is sent no stop: Wardyn cannot reach a revoked runner, which contains its own sandboxes once it learns of the revocation. A run an older replica fails to tear down during a rolling upgrade is not marked: stop it again with `POST /runs/{id}/kill`.
- Two idle entrypoints starting together in one sandbox now build the Java trust store once. The start's lock was a directory made with `mkdir`, and with a mkdir that reports success when the directory already exists, both entrypoints took the lock, and one of them could exit with an error while the other built. The lock is now a file the shell creates only if it is not there. A lock left by an older image, a directory, still refuses this start, and both forms of a stale lock are cleared. The idle script's text changes with it, and a task sandbox started by 0.11.0 through 0.12.0-rc.1 still gets its folder bring-back and its no-network restart after the upgrade.
- A call to an MCP server that runs in its own sandbox now has its audit record kept before it is relayed, as a call to a remote MCP server does. For an approved call to either kind of server, that record now names the approval that released it. When the record cannot be kept within 5 seconds, the proxy answers 503 with Retry-After and the server's sandbox is sent nothing.
- Retrying a person's `recordings` erasure after the recording store failed to delete now deletes the recordings even when the run-history retention sweep deleted the runs in between. The sweep keeps the run's creator on its tombstone until the deletion succeeds (migration `0711_recording_erasure_pending`; split-role installs: it grants `SELECT, INSERT, DELETE` on `recording_erasure_pending` to every role granted `UPDATE` on `agent_runs`, other than its owner). The upgrade takes every erasure begun before it on a run still kept as owed, so retry each person's `recordings` erasure once; until then, a run the sweep deletes keeps its creator on the tombstone. A run an older sweep already deleted with no creator cannot be found: delete its recording by hand. This holds only with no older server running beside the new one, so stop every older server before the upgrade, as the chart's `Recreate` rollout does: an older server's sweep blanks the creator, and an erasure it fails records no owed deletion, even after the upgrade.
- A virtual machine run whose VM boundary is turned off (`confinement_floors.ignore_vm_boundary` on its governance profile, or `WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY`) is no longer started at another class when its runner stops offering the class it was admitted at between create and start. It keeps that class, and the runner refuses it.

### Security

- A child run starts only when the parent run's owner had `limits.allow_child_runs` on both when the parent run started and now. A parent started while its owner's profile had it off could start children once the profile turned it on. A run started by an earlier version, 0.12.0-rc.1 included, starts none.

### Documentation

- **Monitoring now says which egress sends wait for their audit record in server mode, and where the run client and environment are not stored.** A send that must be recorded waits for wardynd to keep its record when the server's proxy image is a release of 0.12.0-rc.1 or later; the stored audit rows that `GET /api/v1/audit` serves do not carry a run's client or environment. The warm pools page now says why a warmed pod is not handed to a run and where to see what a claim saves on your own cluster. The macOS package and runner registration pages and the hybrid laptops page now say that current release packages are signed with a Developer ID and notarized, and that some earlier ones and a build made without the signing secrets are unsigned. The pod-hardening page names the read-only root test for operator-built images, and the high-availability page says what 0.12.0 changed for registered runners and that one replica still holds each runner's session.

### Corrections to the 0.12.0-rc.1 notes

- Correction to the 0.12.0-rc.1 notes on a site's upstream proxy that cannot be resolved: the run fails to start or revive (the notes said it stops). The secret must hold an `http://` URL with a host; the port defaults to 80. A No network run and a run on a person's runner skip this setting; a No network run still has no egress.
- Correction to the 0.12.0-rc.1 notes on run-only API tokens (`api_runs`): the token can check and submit runs and their inputs, read the status, events, output and audit rows of runs created through the same trust, and read its own identity. It cannot list, change or stop runs.
- Correction to the 0.12.0-rc.1 notes on rolling the control plane back to 0.11.x while 0.12 runs are live: a run started by the server itself answers 503 for each send its proxy must reserve with the server, because the earlier release has no route to reserve it: approved sends, sends carrying an injected credential, requests other than GET, HEAD or OPTIONS, and new tunnels. End every live 0.12 run first.
- Correction to the 0.12.0-rc.1 notes on rolling back to 0.11.x with child runs: in an earlier release's run retention, a batch that selects a parent while one of its child runs would remain is rejected whole (foreign key error 23503), and repeated failures can stall retention for unrelated runs. End and delete every child run before rolling back, or stay on 0.12.
- Correction to the 0.12.0-rc.1 notes on the AWS sign-in: when the provider pins no account and role, Wardyn uses the only available pair or asks you to choose among several.
- Correction to the 0.12.0-rc.1 Known issue on the agent images' Debian packages: the HIGH CVEs with no fixed Debian version are the ones the 0.11.0 agent image scan reported in git (`1:2.47.3-0+deb13u1`, the version Debian trixie lists) and in libexpat1, libacl1, libattr1 and libsasl2-2. The agent images are built from the same Debian trixie base and are expected to carry them.

### Corrections to the 0.11.3 notes

- Correction to the 0.11.3 notes on identity controllers: the notes said to mint a controller's token only once every replica is upgraded. Create the controller itself only then, too: an older replica treats a controller as an ordinary identity, so a workload binding or an inbound trust could be created on it there. See [identity controllers](docs/operations/api-tokens.md#identity-controllers).

### Corrections to the 0.11.2 notes

- Correction to the 0.11.2 notes on the Kubernetes per-class NetworkPolicy canary: a class is withdrawn when its standing canary verdict refuses new sandboxes, unless an override admits it. With `WARDYN_K8S_ALLOW_UNENFORCED_NETPOL` set, a class whose check found NetworkPolicy not enforced is still offered for plain sandboxes; with `WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY`, an acknowledged class is still offered. Neither override applies with the agent-sandbox runtime. One inconclusive check does not withdraw a proven class; three in a row do.

## [0.12.0-rc.1] — 2026-12-14

### Defaults changed by this upgrade

These outcomes change without any setting. Each names the candidate that first ships it.

- **An AWS sign-in runs in `wardynd`, with no sign-in sandbox (0.12.0-rc.1).** It reaches deployments with an enabled `bedrock_sso` model provider or an organisation AWS CLI component. `wardynd` itself now asks AWS IAM Identity Center for the link and code and reads the person's accounts and roles, so it must reach `oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com`, through `WARDYN_DAEMON_PROXY_URL` where its egress needs a proxy; setup status shows a reach row for each. Set `WARDYN_AWS_SIGNIN=sandbox` for the sign-in sandbox.
- **The `wardyn_groundtruth_*_total` counters on `/metrics` are one series per node (0.12.0-rc.1).** Each carries a `node` label (empty for the Compose sensor) and keeps its last value while the node is listed, up to 7 days after its last beat. A dashboard or alert on a bare name now reads one series per node: use the new `wardyn_groundtruth_observed_live`, `wardyn_groundtruth_dropped_live`, `wardyn_groundtruth_dropped_unmapped_live` or `wardyn_groundtruth_observed_by_kind_live{kind}` gauge for the sum over the live nodes, or `sum by (…)` over the counters. The same applies to the OTLP metrics export.
- **A person's own MCP server's tools are `mcp__own-<name>__<tool>` in runs created after the upgrade (0.12.0-rc.1).** A person's rules and walls that name such a server's tools as `mcp__<name>__<tool>` no longer apply to it in those runs; change them to the new name. Organisation MCP servers keep their names, and a run created before the upgrade keeps its names. Rename every organisation MCP server whose key starts `own-` (a name that starts with the word "Own"): until it is renamed, its key is in the namespace of people's own servers, and saving it again asks for another name.
- **A run stops when the site's upstream proxy cannot be resolved (0.12.0-rc.1).** When `upstream_proxy_url` or `upstream_proxy_secret_ref` is set and Wardyn cannot turn it into an `http://` proxy URL the proxy can load, a new run is failed and a revive is refused with `upstream_proxy_unresolved`. That covers a secret that cannot be read or does not exist, a reserved secret name, no secret store, and a value that is not a loadable `http://` URL. Check Site settings: the upstream proxy URL, or that its secret exists and holds an `http://` URL with a host and port. The `run.upstream_proxy.resolve` row names the reason. A site with neither setting runs with direct egress, as does a No network run or a run on a person's runner.

### Added

- An AWS sign-in for a `bedrock_sso` model provider or an AWS CLI component can run without a sign-in sandbox. With `WARDYN_AWS_SIGNIN=server`, `wardynd` requests the device code from AWS IAM Identity Center itself, the person approves it in their own browser, and AWS returns the session to `wardynd`, which stores it in that person's own secret namespace as before. `POST /api/v1/model-providers/{id}/sign-in` answers the verification link and code, `GET` on the same path reports progress, and `wardyn provider sign-in <id>` does both from a shell. It is a device-code sign-in, as the sandbox sign-in is. `wardynd` must reach `oidc.<region>.amazonaws.com` and `portal.sso.<region>.amazonaws.com`, through `WARDYN_DAEMON_PROXY_URL` where one is set; Setup shows a row for each.
- A model provider's service grant can authenticate to its identity provider with a signed client assertion (`private_key_jwt`) instead of a client secret. Set `client_auth` to `private_key_jwt` and `client_assertion_audience` on the grant, generate a key with `POST /model-providers/{id}/service-grant/key` and register its certificate with the identity provider. Keys rotate with the same stage and promote routes as secrets. A server older than this release sends no token request for such a grant; switch it back to a client secret before running one.
- Runs can name the client and environment they are launched for: `client` and `environment` on `POST /runs` (`wardyn run --client --environment`), kept on the run, inherited by child runs, filterable with `GET /runs?client=&environment=`, and cleared by a person's run-text erasure.
- Audit sinks, OTLP spans and logs, and model-gateway identity tokens carry a run's declared client and environment (`data.run_client`, `data.run_environment`; `wardyn.client`, `wardyn.environment`; `wardyn_client`, `wardyn_environment`).
- Saving the Local MCP servers setting as Off asks first. It says how many templates and components hold an MCP server that starts from a command and will be refused, from the new admin-only `GET /api/v1/site-config/local-mcp-usage`.
- **Sign out everywhere** in the People drawer lists the service identities the person sponsors, with an unticked box, "Also suspend these services". Ticked, it signs the person out and then suspends each service with the existing suspend: its tokens are refused, its runs end, waiting ones included, and an admin resumes it later with `wardyn service-identity update <name> --resume`. Left unticked, the sign-out is what it was. `GET /api/v1/service-identities` takes `?sponsor=`, `wardyn service-identity list` takes `--sponsor`, and `wardyn session revoke` takes `--sessions-only` for the sign-out that leaves the person's API tokens and SSH keys.
- `GET /api/v1/audit` and `GET /api/v1/audit/export` take `cp_contact=lost`, which lists only the rows a proxy reported while it had lost contact with the control plane (egress decisions, DNS queries, Git transfers, call ends, scan bypasses). Any other value is `400` `audit_invalid_cp_contact`.
- A macOS sandbox's MDM device certificate check can be required and narrowed. With `mdm_device_cert_required` on (`PUT /api/v1/runners/settings`), a macOS sandbox is refused at placement and at token renewal while no MDM device CA is set, rather than placed unchecked. `mdm_device_cert_match` passes only certificates that meet every part it sets: client auth listed, and a subject O or OU in its list. Both are off by default.
- An organisation with more than one MDM CA issuing device certificates lists each CA's CRL: `PUT /api/v1/runners/settings` takes `mdm_device_crl_urls`, up to 7 more CRL URLs beside `mdm_device_crl_url`. Each list is matched to its CA by its signature, and a Mac's certificate is checked against its own issuer's list. Before, only one CRL was read, so a Mac with a certificate from a second CA in the bundle was refused. (#4116)
- A run that fails before its agent starts (an image that cannot be pulled, a refused start, a failed input stage) now records a `run.complete` audit row with `exec_started` false, so `wardyn run --wait` and `wardyn apply --wait` end at once instead of waiting up to 30 s for an exit that will never come (#4650). A run failed after its agent started, one whose start could not be tracked, one whose agent start call failed (that failure does not prove the agent never ran), and one whose held pod may have been released, gets no such row.
- Killing a run kills its child runs, and a child run ends when its parent does.
- `network: "proxied"` on a run's extra container runs it in a pod of its own, reached only through the run's proxy over HTTP, so it is allowed where recording is required (Kubernetes server deployments whose runs namespace proves NetworkPolicy enforced).
- MCP tools are pinned. A run records each tool's description the first time it lists it; a tool whose description or schema later changes is left out of the tool list and its calls are refused. Admins can pin tools on an MCP server's component with `mcp.tool_pins`, and `wardyn mcp pin` computes the pins. A registered runner from an earlier release is refused a run whose servers carry pins. Every answer from a brokered MCP server is now read: a JSON answer over 10 MiB is refused; use an event stream for larger results.
- A model provider that goes through your organisation's gateway with each person's own credential can be allowed on people's own runners: set `allow_person_credential_on_laptop_runners` on the provider. Such a run is placed only on a runner a security admin marked as a managed device, and the runner is sent that provider's gateway address alone. A proxy image from an earlier release refuses such a run's configuration.
- Governance profiles can cap each run's model use: `max_run_model_tokens` and `max_run_model_requests_per_minute`. The run's proxy checks before each model call and answers `budget_exhausted` (403) or `budget_rate_limited` (429, with `Retry-After`). An answer that cannot be counted, such as a stream cut before its usage, ends the run's token budget.
- Kubernetes: a platform's own controller can start a pod under a run's governance. In a namespace the operator names in `k8s.adoption.namespaces`, every new pod is held at admission. Wardyn checks it against a run created with `workload.kind: "adopted"` and the run's one-time ticket, and starts it only if it matches. The pod's egress then goes only through the run's proxy, and the run ends when the pod ends. Wardyn never edits the pod. It needs Kubernetes 1.30 or later, a namespace that enforces the restricted Pod Security level, and `WARDYN_START_AFTER_READBACK` on. It runs on the control plane's own Kubernetes only, not on runners, and not for organisations that require session recording. See [Adopted pods](docs/operations/kubernetes-adopted-pods.md).
- `wardyn_revocation_seconds` now times a person's kill (kind `kill`), from the request until the run's credentials were revoked and its sandbox was confirmed stopped. The `run.kill` audit row carries the same time as `elapsed_ms`.
- Policies can refuse an MCP tool call by its arguments with `tool_arg_rules`: each rule names one tool and tests arguments by JSON pointer with `eq`, `in`, `prefix`, `min` or `max`. The rules only refuse, and rules from every policy layer all apply. A registered runner from an earlier release is refused a run that has them. An unattended run in a macOS VM is refused when its policy has `tool_arg_rules`, because that runtime cannot use the gated lane. On an interactive run, an exec run, or a run of a harness with no hold lane, a tool of an MCP server inside the sandbox is not argument-checked.
- Each brokered git request the forge answers now writes an `egress.git.transfer` audit row with the bytes sent to the forge and read back (`bytes_out`, `bytes_in`). A run on a registered runner writes it once the runner and the organisation both run this release.
- A `github_token` grant can limit the branches and tags a run reads with `read_refs`. The run's proxy serves such a repository only over git protocol version 2, shows the run only the allowed branches and tags, refuses a fetch that does not start from one of them, and refuses pushes when the run's pushes are not confined to its own branches; the GitHub CLI cannot read the repository's files, pull request contents or Actions. It narrows the run, not the GitHub App token, and history reachable from an allowed ref stays readable: see [Limit which branches and tags a run can read](docs/POLICIES.md#limit-which-branches-and-tags-a-run-can-read).
- `WARDYN_K8S_READONLY_ROOT_IMAGES` (chart `k8s.readOnlyRoot.images`) lists the digests of agent-claude-code or agent-full images you build from this release's recipe, so they get the read-only root too.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0700_run_pod_adoptions` grants `SELECT, INSERT, UPDATE, DELETE` on `run_pod_adoptions` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it a run that adopts a pod cannot be stored.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0701_run_window_leases` grants `SELECT, INSERT, UPDATE, DELETE` on `run_window_leases` to every role granted `DELETE` on `run_attach_leases`, other than its owner, and takes every other role's access away. Without it, under `WARDYN_HA`, a Mac or local window's input lease cannot be written.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0702_run_mcp_tool_digests` grants `SELECT, INSERT, UPDATE, DELETE` on `run_mcp_tool_digests` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it a run's proxy cannot store the first description it saw for each MCP tool, and keeps it only in its own memory.
- Inbound federation can give a CI job a run-only API token. A trust with scope `api_runs`, added only with a second person's approval, exchanges each provider token once for a token of its service identity that lives at most 15 minutes and can create runs and read their status and output, and nothing else. It reads only runs created through the same trust, and cannot list, change or stop runs. Delete `api_runs` trusts and wait 15 minutes before rolling a server back to an earlier release.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0703_inbound_api_runs` grants `SELECT, INSERT, UPDATE, DELETE` on `inbound_exchange_replays` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it an `api_runs` trust's token exchange cannot record the token it took.
- Child runs: an agent in a run can start a child run through its proxy, and the run's owner through `POST /api/v1/runs/{id}/children`, when the owner's profile sets `limits.allow_child_runs`. The child gets the parent's owner, runner and setup and never more than the parent's current policy, and a tree is at most three runs deep below its first run.
- A child run's token names its parent runs in nested `act` claims, nearest first, under the run's own, and so does its model-gateway token, with the first run's portal. The embedded identity provider only: under SPIRE the lineage is in the run's record and audit rows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0704_child_runs` grants `SELECT, INSERT, UPDATE, DELETE` on `run_tree_model_tokens` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it a run's model usage cannot be stored.
- A tree of child runs keeps its first run's token budget, so child runs still live under a first run that has ended are held, or killed if their proxy does not confirm the hold, as soon as the tree's tokens are used (#4728). Migration `0707_run_tree_root_max_tokens` adds the nullable `run_tree_model_tokens.root_max_tokens`; a tree whose children started before it holds nothing, as before.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0706_service_identity_sponsors` grants `SELECT, INSERT, UPDATE, DELETE` on `service_identity_sponsors` to every role granted `UPDATE` on `service_identities`, other than its owner. Without it no service identity can be read.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0709_endpoint_oidc_spent_states` grants `SELECT, INSERT, UPDATE, DELETE` on `endpoint_oidc_spent_states` to every role granted `UPDATE` on `agent_runs`, other than its owner. Without it a model-provider endpoint sign-in callback cannot record its used state.
- The one-line installer offers to build the Claude Code image at the end of the install. Wardyn publishes no such image, so this was a manual step. Say yes and it builds the image locally from the release's recipe (a few minutes, a few GB), points `claude-code` at it and restarts the daemon; the pin survives upgrades, and a re-run offers to rebuild it at the new version. Say no, or run without a terminal, and nothing changes. `WARDYN_BUILD_CLAUDE_IMAGE=yes|no` answers without asking.
- `wardyn_audit_spool_bytes` reports the size in bytes of the audit fallback spool file beside `wardyn_audit_spool_lines`.
- A service identity can have co-sponsors: up to ten people besides its sponsor, added with `POST /api/v1/service-identities/{name}/sponsors` and removed with `DELETE /api/v1/service-identities/{name}/sponsors/{principal}` (security tier). With `WARDYN_GOVERNANCE_SECOND_HUMAN` on, an add waits for a second approver, and so does a removal from an identity with `sponsor_cap` on. Any sponsor can mint and revoke the identity's tokens. Without `sponsor_cap`, the identity stays usable while any sponsor is signed in. A token belongs to the sponsor who minted it: that sponsor's sign-out or deactivation ends the tokens they minted and the runs those tokens started. Removing a sponsor ends their tokens and the inbound trusts they last confirmed. Their runs carry on under the identity's sponsor, unless that sponsor has signed out everywhere since the run began. If the removed person is signed out or deactivated, the removal ends their runs instead. Removing the sponsor makes the longest-standing co-sponsor whose account is still active the sponsor, and is refused when there is none. Changing the sponsor with `PATCH` still revokes every token and ends the identity's running runs, and now also ends every co-sponsor. CLI: `wardyn service-identity sponsor add` and `sponsor remove`.
- With `sponsor_cap` on, a service identity with co-sponsors is capped by every sponsor at once: a request is allowed only what each sponsor's own request would be allowed. Every sponsor must stay resolvable: signed in at least once, with an email the sign-in rules still accept, and able to run in the unit the request names. While one is not, the identity's capped requests are refused, and the refusal's audit row names that sponsor in `sponsor_blocking`. Adding a co-sponsor who cannot be resolved is refused with 422 `service_identity_sponsor_cap_unresolved`, and so is turning `sponsor_cap` on while any co-sponsor cannot be resolved; the audit row names that co-sponsor.
- Co-sponsors need every server on this release. While a server of an earlier release is connected to the database, adding a co-sponsor, a co-sponsor's token mint and a co-sponsor's trust confirmation are refused with 503 `service_identity_sponsors_peer_too_old`. Before rolling back to an earlier release, remove every co-sponsor: an earlier release judges a co-sponsor's token by the sponsor's session alone, and caps the identity by the sponsor alone.
- An approval-rule edit that is pending at the upgrade, or proposed on one release and approved on the other, is always answered stale. Propose it again after the upgrade.
- During a rolling upgrade, an image request held by a 0.12 server cannot be approved through a server of an earlier release (it answers 500). Approve it once every server is on 0.12.
- Before rolling the control plane back to 0.11.x, end every live 0.12 run. Until then each of its model calls, non-GET requests, approved sends and tunnels answers 503, because the earlier release has no route to reserve them.
- Before rolling back to 0.11.x, end and delete every child run, or stay on 0.12. An earlier release's run retention cannot delete a parent while a child run is stored (foreign key error 23503), and retention then stops for every run.
- A service run keeps renewing its token, and a paused one resumes, when a co-sponsor is removed or promoted while the check of the run's sponsor is under way: the check reads the identity again and carries on under the sponsor it then names. A co-sponsor change alone never ends it. A workload binding's delete makes the same second read, so a change that lands mid-check no longer reads as a service without authority.
- A direct co-sponsor removal that could not end every run it was to end is still applied, and its `500` now says `runs_end_failed` and names the remedy, as an approved removal's answer does: stop each run the `service_identity.sponsor.remove` audit row's `runs_left` names. When the identity's run list itself could not be read, no run is named, and the answer says to list the identity's runs with `GET /api/v1/runs` and stop each with `POST /runs/{id}/kill`.
- Creating a workload binding is refused `409` `service_identity_inactive` while the identity's sponsor's access is revoked, for example when they are deactivated, even if a co-sponsor's is not: the binding launches as the sponsor, so it could never launch.
- A `PATCH` that turns `sponsor_cap` on and hands the identity to another sponsor is no longer refused for a co-sponsor whose access cannot be read: the hand-over ends every co-sponsor.

### Changed

- `GET /api/v1/model-providers/credentials`, `GET /api/v1/templates` and `GET /api/v1/governance/requests` page by `?limit=&offset=` like the other lists (200 rows unless asked for more, at most 1000), and `X-Wardyn-Truncated` says another page follows. The credential inventory keeps its counts for the whole fleet on every page and decides key domains for the page's people only. The templates and requests are cut after the caller's visibility test, so only the page's templates are read and decoded. `ListTemplates`, `ListGovernanceRequests`, `wardyn template list` and the console read every page.
- The console labels the default Local MCP servers choice "Enforced (default)" instead of "On (default)". The stored value is still `on`.
- The refusal a workload launch meets when its namespace binding no longer carries authority now says that, when the service identity is suspended, an admin can resume it and the binding works again.
- The 0.10 line is end-of-life: it gets no further fixes, security fixes included, and the nightly scan of published images no longer covers it. Upgrade to 0.11.2 or later.
- `wardynd -gen-age-key`, `wardynd -rotate-age-key` and a local-mode boot without `WARDYN_AGE_KEY` now mint a hybrid post-quantum age key (`AGE-SECRET-KEY-PQ-1…`, ML-KEM-768 with X25519). An X25519 key (`AGE-SECRET-KEY-1…`) is still read, so nothing changes for a deployment that keeps one; rotate it with `wardynd -rotate-age-key` to move to a hybrid key. A release before 0.12 cannot read a hybrid key, so rolling back after the rotation needs the dump and `.bak` key file from before it ([The secret store's age key](docs/POST-QUANTUM.md#the-secret-stores-age-key)). Any key minted on 0.12 is hybrid, on a new install or for a new `WARDYN_PLATFORM_KEY_FILE`. No earlier release starts on one, `WARDYN_ALLOW_UNKNOWN_MIGRATIONS` or not.
- Dependency updates: `filippo.io/age` 1.4.0.
- A security admin's read of `GET /drives` now carries `placement_eligible`, `alt_runner_id` and `home_runner_id` on each drive. `alt_backend`, `alt_host_root` and `mounts_from` stay a super admin's, like `host_root`.
- When the organisation sets an MDM device CA, a running macOS sandbox's Mac is checked again at each renewal of the run's token. A certificate revoked or expired since the sandbox started stops its token renewals, so it ends when its lease lapses; while the check cannot be made, the renewal is retried and no token is given. Before, a later revocation did not reach a running sandbox. (#4116)
- `docs/operations/workloads.md` no longer says Wardyn never takes over a pod it did not create; see the governed-namespace exception ([Adopted pods](docs/operations/kubernetes-adopted-pods.md)).
- A person's suspension now ends the app sessions each server replica was reusing at once, instead of within 30 seconds, and `wardyn_revocation_seconds` times it on each replica (kind `suspend`).
- With several replicas, a Mac or local window now holds the run's input on every replica, not only on the one that opened it. Opening one ends every browser desktop with control of the run, and a desktop opened meanwhile only watches. The open waits up to 3 seconds for the other replicas, and a window whose replica cannot reach the database for 4 seconds closes with reason `lease_lost`. A single replica is unchanged.
- On a run this server starts, the egress proxy now has the audit record of a request kept before it sends one that carries an added credential, uses a method other than GET, HEAD or OPTIONS, was released by an approval, or opens a tunnel the proxy cannot read. When the record cannot be kept within 5 seconds, the proxy answers 503 with Retry-After and sends nothing. Needs the proxy image of this release or later; an older or unrecognised proxy image runs as before.
- With `WARDYN_K8S_READONLY_ROOT` on, runs on this release's agent images (agent-base, agent-codex-cli and agent-aws-sso), pinned by digest in any registry, get a read-only root filesystem. Their home is copied from the image at pod start, and `/tmp` and `/var/tmp` stay writable.
- agent-full now keeps cargo's registry and installed binaries under `/home/agent/.cargo`.
- Extra containers that share the agent's sandbox are now also refused where the run's governance profile, the owner's walls, the run's own policy or the organisation's chosen default set a recording level above off. Set an extra's `network` to `proxied` to run it in its own pod behind the run's proxy, where its HTTP requests are in the run's egress audit.
- New Run now says beside Callable from outside the run that a background run (Keep it running) has no browser access, so the switch must be on to reach that port (#3788).
- The console's notices come in a compact size for a sentence or two inside a dialog, form, list row or pane, with a tone glyph, a border of one strength for every tone and the words in the foreground colour. The Record pane's session notices, the token claim warning, the pool and limits load errors, the stale Waiting note, the providers save notices and the support-ended strip now use it (#3071).
- The eBPF ground-truth counters `wardyn_groundtruth_observed_total`, `wardyn_groundtruth_dropped_total`, `wardyn_groundtruth_dropped_unmapped_total` and `wardyn_groundtruth_observed_by_kind_total` on `/metrics` and in the OTLP metrics export are now one series per node (`node` label), so a node going silent no longer lowers a counter. The new gauges `wardyn_groundtruth_observed_live`, `wardyn_groundtruth_dropped_live`, `wardyn_groundtruth_dropped_unmapped_live` and `wardyn_groundtruth_observed_by_kind_live` carry the sum over the nodes that beat in the last 24 hours.
- An AWS sign-in no longer starts a sandbox: `WARDYN_AWS_SIGNIN` defaults to `server`, and the console shows AWS's verification link and code, with an account and role picker where the provider pins none. Wardyn stores the person's AWS session (access token, refresh token and client registration) in its secret store and renews it, as before. At AWS that session can reach every account and role assigned to the person; the limit to one account and role is Wardyn's own. Set `WARDYN_AWS_SIGNIN=sandbox` to keep the sign-in sandbox; that value is removed in 0.13.0.

### Fixed

- **An egress decision kept in the audit spool now changes its run once, when its row first reaches the database.** The 202 for a spooled decision post moves only the run's idle and agent-activity clocks, to the row's time and never back. The denial count, the re-auth timeout count, the upstream fault hint and the copy to the audit sinks apply on the row's first append, whether that is the proxy's direct retry, the drain of one replica's spool or the start-up retry of a quarantined line. A decision spooled on several posts or replicas applies them once. The fault hint follows the latest fault or recovery by row time, so a fault that lands after a later recovery leaves the hint cleared. A spooled `egress.reserve` row now reaches the sinks once, on its drain. A line spooled by an older release is applied once more on its first drain after the upgrade (its denial and re-auth timeout counts, and a second sink copy): drain the spool before upgrading, or expect that one repeat. An `egress.*` row of a VM guest's relay-lane flow now carries `relayed: true`, and `wardyn_egress_decision_record_seconds` no longer times a row the spool kept. This closes the known issue listed under 0.11.0-rc.6.
- A run whose agent exits 99 and whose sandbox spec record cannot be read now ends with `reason` `kernel_enforce_unknown` on its `run.complete` row, and no exit code is stored: Wardyn cannot say whether its kernel enforcement was lost. A run with `kernel.enforce: on` whose record reads still ends with `kernel_enforce_lost`.
- Run dispatch and data-out rules now follow what was recorded. A dispatch refused before the runner is asked to create abandons its pending proxy start. A held pod's managed-settings row is written once its containers have started. A VM whose runner reported no machine fails with a row and hint naming the machine report. Withholding one GitHub grant removes only its own repositories from the git broker. An `until` decision's bounds and a person's `until` approve are judged on the database clock. Opposing `always` egress verdicts stamped at the same time leave the workspace's lists as they are at boot. An MCP call's first send is recorded only for the proxy whose policy is in force. A run that reached a sandbox with no recorded `data_out` rule answers `503` `data_out_unreadable` at the content doors.
- A Docker proxy revive whose container create errors after the engine made the container no longer reports the old proxy as kept. The old proxy is already removed, so the revive fails as having no proxy serving, and the unstarted container it made is removed so a retry at the same generation can start the proxy (#4657).
- **The Helm chart's adoption admission policies and bindings now carry the release namespace in their names (#4745).** The four `adoption-*` policies and bindings for `k8s.adoption.namespaces` were named from the release alone, so two releases of one name in two namespaces collided. They are now `<namespace>-<fullname>-adoption-*`, cut with a hash when long, and `WARDYN_K8S_ADOPTION_POLICY_PREFIX` and the ClusterRole's `resourceNames` follow. A governed namespace reads not ready from when Helm prunes the old policies until the Deployment has rolled; pods in it stay held. See the chart README's upgrade note.
- **The Helm chart's cluster-scoped admission policies, bindings and warm-pool PriorityClass now carry the release namespace in their names (#4370).** Two releases of the same name in two namespaces rendered the same names for the agent-sandbox gate and ungate policies and bindings, the Service and EndpointSlice policies and bindings, and the PriorityClass, so the second install failed or fought the first. They are now `<namespace>-<fullname>-<suffix>`, cut with a hash to 63 characters when longer. An upgrade creates the new objects and prunes the old ones in one revision. A PriorityClass name set in `k8s.warmPoolPriorityClass.name` is kept as written. See the chart README's upgrade note.
- **Two promotions of one recorded run racing near the requirements cap no longer clear the promoted marker.** The host merge and the marker now land in one guarded update, so a request that loses the race to the cap changes nothing instead of restoring the marker it had read as unset (#4646).
- Pausing a run, by a person or by the idle sweep, now asks the run's own target whether it can freeze, not the deployment's own runtime. A run on a registered runner is no longer given a freeze attempt that cannot work (#4715).
- **Handing a service identity to a new sponsor now ends its running runs, as a suspend does.** Before, a run started under the old sponsor kept getting gateway and identity tokens under the new one. A run that started before the hand-over is also refused those tokens, and so is any run of a suspended service identity.
- The inbound rate limit no longer resets for every run and caller once it tracks more than 1024 of either. Past that it drops only those whose limit has refilled, so one that has used its limit up stays limited. If more than 1024 are spent at once, it drops the one closest to refilled.
- A desktop app declared under another name (`kind: desktop`) now gets the take-over and the needs-you desktop entry when the run's data-out rule allows it (the app named `novnc` always does), and the Policies screen marks it as a desktop (#3397).
- After a reload while you hold control of a run, the needs-you banner still opens the desktop app the server chose. `GET /approvals` now gives a take-over row someone holds `surface` and `app`, the answer the take-over itself gave, so a declared desktop app the gateway refuses is no longer entered in its place (#4742).
- The content scanner now recognises hybrid post-quantum age secret keys (`AGE-SECRET-KEY-PQ-1...`) as it does X25519 ones: the finding is critical and the value is masked.
- Single-choice lists in the console, such as the barrier tier, the decision scope, the runner and change filters, the playback speed and the policy data-out and recording levels, share one radio group. Each is one Tab stop and moves with the arrow keys, and the Walls quality switch and the policy levels now do the same.
- A workload read now answers `PAUSED` for a workload whose current run is paused, as a run read does, instead of `RUNNING`, and the Workloads page shows it as Paused (#4714).
- The audit action reference now documents the `secret.read` rows the Azure CLI and kubectl doors write (`source` `cli` and `purpose`).
- The audit action reference and the threat model no longer say a restored backup keeps an erased credential unreadable. Only a credential row put back into the same database stays unreadable; a full backup taken before the erase also holds the person's key.
- On a Docker runner, two revives of one run's proxy no longer overlap: the second waits for the first, so it cannot write off the decisions of the proxy the first is starting. A proxy stop that removes a proxy a revive started meanwhile now settles that proxy's decisions at once, and no laptop local model stays reachable from its addresses (#4712).
- On Kubernetes, a run's explicit CPU or memory request is now shared between the agent and its extra containers the way their limits already were, so their summed requests no longer exceed it.
- With several replicas, deleting a kept Mac machine or a Mac disk drive through a replica that does not hold the Mac runner's session now reaches the Mac at once, instead of answering that the Mac is offline and waiting for the next minute's sweep. A run that ends on such a replica now has its runner erase the run's resident secrets at once.
- A revive of a macOS VM run is now refused by the control plane with `409` `revive_unsupported` (it was `502` `revive_substrate_unreadable`); an egress edit of such a run that falls back to a revive answers `409` `egress_edit_unsupported`.
- A runner lease is no longer sent for a run that has already ended, whether on its first lease, a token renewal or from the replica holding the runner's session.
- A unit admin's audit feed now refuses the `origin` and `exclude_dest_category` filters with `400` `audit_unit_data_filter`, since both read row data the unit view does not serve.
- A run now waits for a full runner whose per-run limit is below the run's size, such as the 2-CPU default on a runner registered with the proposed 1 CPU per run, instead of being refused with `placement_capability` (#4743). It is cut to that runner's per-run limit, as it is when the runner has room.
- Erasing a person (`audit_personal_fields`) now blanks a list source's `created_by` and `updated_by` when they name the person; before, a source kept the account id of whoever created or last changed it.
- A run's image-build failure hint and its `run.build` failure rows, and a revive's image admission refusal and its `run.revive` denied row, no longer print a workspace's saved base image reference; they name the saved image instead (#4669). The success rows of a build are unchanged. An image a member named in the request is still named in a build failure; the builder's own error stays in the server log. A revive cannot tell the two apart, so it never prints the stored reference.
- A run's policy view now finds the help contact of the restriction that decided a value by the restriction's id, which the run's policy record stores beside its name, so a restriction that was renamed, or whose name was reused, no longer shows another restriction's contact on an older run. A run recorded before the id was stored shows no contact for a restriction (#4394).
- **`wardynd -rotate-age-key` takes the single-instance lock, a listener host name is bound at the address it was judged on, and the audit receipt key rotation row survives a failed hybrid write.** The age-key rotation refuses while a non-HA daemon is serving the database, and writes its key temp files exclusively at 0600, refusing an occupied name. A proxy URL port outside 1 to 65535 is refused for `WARDYN_DAEMON_PROXY_URL` and `WARDYN_DAEMON_PROXY_SECRET` whether or not `WARDYN_DAEMON_PROXY_ALWAYS` lists hosts. Each listener host name (`WARDYN_LISTEN`, `WARDYN_INTERNAL_LISTEN`, `WARDYN_SSH_LISTEN`, `WARDYN_UI_SANDBOX_LISTEN`, `WARDYN_METRICS_LISTEN`) is looked up once at boot for every listener that names it, and the boot checks and the bind both use that one address (`localhost` is bound at 127.0.0.1); the UI-sandbox gateway's fallback URLs keep the host as written. A name that does not resolve is logged, refused, saying so, by the plaintext, demo-token and `-local-mode` refusals, and never bound: boot stops, except that the SSH gateway stays off and unadvertised. A plain-HTTP `WARDYN_ORG_URL` is accepted only when its host is `localhost` or a loopback address. `wardynd -rotate-audit-receipt-key` records its `secret.rekey` row when the hybrid write fails, with `hybrid` `not_stored`, and still exits nonzero. Each Docker image build forwards its output to the operator log through a line writer of its own and flushes its last fragment when it returns.
- The egress proxy's upstream connections and model lists: a client that half-closes after its request still receives the upstream's reply (for up to 90 seconds); an HTTP response sent before the client speaks is refused however its first bytes are split; a first-use approval denial row carries its approval ID; a CONNECT refused only because the run holds the most tunnels it may gives back its once approval for the retry; a failed start leaves no listener bound; a run's `allowed_models` list also holds a model named in a `deployments` or `engines` path segment; and a refused model name is masked for registered secret values before it is cut for display. Shutdown waits, within its drain reserve, for open tunnel handlers to report their last decisions before the decision sink closes.
- The egress proxy's injected-credential path now refuses a plain-HTTP request to a host-owned rule when the credential cannot be resolved (a deny row, a 502, nothing sent upstream), resolving the rule once; its last-good warning logs the failure class and status without the control plane's response body; a credential answer is read up to 64 KiB and refused above it; a Bedrock redirect leaves an active provider fault in place until a 2xx answer; and an already-expired AWS role credential answer takes the renewal retry interval.
- The approval-rule dry run reads at most 1,000 pending approvals, newest first, and sets `pending_truncated` when more are left; it stops reading when the caller goes away, and each pending row names the stored enforce rule that would approve it live in `taken_by`. A held rule edit applies only to the stored rule (id and version) it was proposed against, a direct rule edit's audit row names the version it replaced, and a notification test send is refused with `503` (`approval_notify_test_busy`) while audit writes are backed up, so every delivered test has its audit row.
- A SCIM PATCH acts only on the work address, `emails[type eq "work"].value`; the address of another type is ignored, and an emails path filtered on the current value answers `400` `invalidPath`.
- A governance profile's policy reference now names the profile only when the stored name is at most 128 bytes with no control character, the rule the profile writer applies; any other name leaves the reference unnamed with its owner, email, request address and request text intact.
- A GitHub token grant whose requested permission level is empty, `none` or not read, write or admin now holds no permission for that key, only the implicit `metadata: read`; read and write levels keep their ceilings. The `credential.revoke` row for a GitHub token now carries the disposition the revoke transaction stored, decided on the database's clock.
- A sandbox on a registered runner is now looked up in the runner's current registration on every call. After the runner is removed its sandboxes answer `runner offline`, and after it is replaced they reach the replacement connection, including for a create that finishes during the change.
- Closing the syslog audit sink more than once, or from several goroutines at once, now runs one shutdown: the connection closes once and every call returns that shutdown's result.
- **Runner registry and workload recovery.** The runner list reads each page's capacity under one shared time budget. `GET /api/v1/runner-pools/{id}` and a `cursor` query parameter on the pool list (with the `X-Wardyn-Next-Cursor` response header) reach every pool past the first page. A slow workload status write no longer delays workload termination or launch recovery, and the new `workload_recovery` sweep reports its health. A runner registration token is spent only when its runner is inserted. A ground-truth batch reads each distinct run once. A staged service grant secret's dates are stored after its record settles. Internal routes are matched by method and route pattern, and a Bedrock grant renews only against the sign-in portal it was granted for. A Bedrock SSO run started before this release is refused at its next credential read and must be started again.
- On a runner, the decisions a proxy never delivered are counted as an exact loss only when its session with runnerd ends with a TLS close (close_notify) after every correction of its drained reply. A connection that just ends, as a killed proxy's does, is counted as an estimate. A proxy ends its session without a TLS close while a correction is still unsent, and the Docker runner stops a proxy for up to 10 s before it removes it (#4655).
- **The Custom components card now turns Local MCP servers back on, and the Branding card no longer takes edits before it has read its settings.** Choosing Enforced while the stored value was Off sent no value, so the server kept Off and the card showed Off again after a success message; Enforced is now sent explicitly in that case. The Branding card showed "Default branding" and an editable form while its first read was still pending, so a Save could replace the stored document with defaults; it now shows a loading indicator until the read answers.
- A run whose create answered an error is settled more completely: a queued run whose insert answered an error is read once the insert has finished, so the row is ended whenever its commit lands, each store and provider call in the settlement is cut at a bound so a stalled one cannot hold the create, and an identity that could not be revoked writes a `run.revoke` failure row for the run and is revoked again in the background. A run create, preview or preflight whose workspace catalog cannot be read when the policy names a workspace mount or repo now answers a server error. A command start whose runner answer arrives past its caller's cutoff is closed and refused even when its timer has not yet run, a held start's expiry call ends with the hold, and an in-place egress edit after an earlier removal keeps the removed host off the recorded allowlist.
- A batch of egress decisions is now answered 202 only once each decision's scan row is stored too, so the proxy retries a missing one. The kubectl token mint now takes only an expiry inside the requested lifetime and still in the future when the answer arrives, and names only the cluster's status and reason in a refusal. The injection route refuses a grant of another kind before the broker is asked. Polling or expiring a stamped approval on a service without the policy gate answers the retryable `approval_policy_unknown` 503.
- A credential resolve whose run grant list cannot be read answers `503` `store_unavailable`, and the proxy keeps its last-good header. An AWS CLI session served after a renewal must keep the row's whole pin (portal, region, account and role), or the resolve is refused as `scope_changed`. The AWS SSO resolve answers its own `x-amz-sso_bearer_token` header and the bare token. Each refusal the AWS sign-in hold answers writes a `secret.read` failure row. An Azure DevOps token is recorded for masking before a once approval is spent. Concurrent cold Azure DevOps resolves on one replica share one redemption.
- **The egress proxy's decision spool keeps every row of an admitted request and replays by cursor.** An admitted request holds a record slot for each row it may write, and the close summary keeps its slot. An admission refused for a full spool whose count cannot be written goes into the close summary. A batch reads the negotiated size once and posts its first record alone when batching has been switched off, and an invalid batch advertisement is read as none. A recovered spool is rewritten with a newline after its last record before the next append. Acknowledging a replayed batch moves a cursor, and the file is cut when it is mostly acknowledged; the acknowledged prefix counts against the spool's caps. The decision output is written from its own goroutine, so a blocked output does not hold up the decisions that mirror to it.
- **Kubernetes runner: exec env names, the orphan sweep, the canary target and relay source lookups.** An exec stream now refuses an environment entry whose name is not a shell identifier, naming the entry, before it starts anything; values still pass through literally. The orphan sweep goes on when one governed namespace cannot be read: it reclaims what it found elsewhere, keeps a run's governed pod and NetworkPolicy in that namespace for a later sweep, and names the namespace in its error. The egress canary's target for an IPv6 API server URL with no port is now `[address]:443`, and an `http` URL with no port uses 80. Resolving a relay connection's source now asks the API server only for the proxy pods that hold that address.
- Policy readback and live egress edits record what happened. A proxy's pause-and-recover flag is recorded only on the start whose report was accepted; a held start's `run.complete` row records `exec_started: false` only when the runner held the agent pod; a failed start's containment is complete once the run's end is recorded; the overdue-start sweep reads its backlog a page at a time; a live egress edit's call budget starts at its first read of the run; and an edit's unresolved-stop answer names the stable reason, with the backend's error text in the operator log.
- A pending takeover past its expiry takes no holder. A portal person's reactivation applies only to a bound portal issuer's own person. Unbinding an identity is refused while a restriction names its principal (`identity_principal_in_use` counts them). A token-lapse mark leaves a stopped agent unmarked. The move sweep walks every page of due moves. A child run is refused under an ancestor whose lease ended. A first group removal opens its sessions, tokens and audit steps beside a refusal audit row. Portal grant lookups expire on the database clock.
- **Run dispatch admission.** `require_inspectable_llm` refuses a run with a harness on the OpenAI Responses route, which has no prompt extractor. A kubectl component alone provisions the per-run CA it needs. An Azure DevOps organisation's host set never names `app.vssps.visualstudio.com`. An own-token injection answers a secret store outage with a retryable 503. An env placeholder is authored from the grant that delivered the variable's value. `run.bedrock.configure` is written after the ceiling re-assertion, so a withheld Bedrock lane writes none.
- The egress proxy's approval records follow the request. A kubectl write that was approved and then refused for want of a cluster token names its approval on the refusal row, with the cause that it was not sent. A keyed MCP call's send is recorded only after its server, credential and gateway identity are ready, so a refusal before the send leaves the key unused. A model gateway request that names a deployment, on a declared route or a known model route, is refused when its query names a deployment or a model; other parameters such as `api-version` pass. A first-use approval raised or rejoined by a held request shows the hold that request has left.
- Each sign-in refused with `claims_overage` (a role or user type that depends on a claim the identity provider withheld or sent in a shape this build cannot decode) is now reported once to the sign-in denial hook and recorded as an `auth.fail` row with reason `claims_overage`. A portal's direct discovery now tries each approved address in the issuer's answer in turn, within its one connection deadline, and a refused address anywhere in the answer still prevents every dial.
- An image admission check whose signature candidates run past the verification bound (more bundles or legacy cosign layers named than are read) and whose read candidates do not satisfy the policy is answered as unavailable and is not kept, so the next check reads again. A signature within the bound still admits. A registry's token challenge cannot widen the scope of a token request: Wardyn asks the token realm for the pull scope of the image's repository alone.
- The egress list credential sweep now retires a staged version once the only pending change naming it is past its deadline, and a unit's model-usage report now counts the opaque tunnels recorded with the scanner off along with those with a bypass row, the same count a run reports.
- **Database locks and sweepers.** A nested lock is held by one operation at a time on its connection, and its context ends when it is released: it neither re-enters nor confirms the key afterwards. A sweep's recorded times are bounded by the database's clock, so a replica whose clock runs ahead cannot hold a stalled sweep fresh. A resigning sweep family leaves a newer term's lock in place. The audit protection check names the `session_replication_role` route together with any other route it finds.
- On the runner link, a frame the peer has consumed is acknowledged within 50 ms even when no more frames follow, so a control frame as large as the replay buffer is sent without waiting on a reconnect. A peer's data on a byte stream after it closed its write half is discarded and its connection credit returned; the bytes sent before the close stay readable.
- **Run placement, queue and MCP restart paths now answer from what they could read.** An MCP server restart whose run state cannot be read answers 503 `mcp_sandbox_unavailable` and audits a denied restart with cause `authority_unreadable`, creating and killing nothing. Placement admission lists the secret inventory when an applicable redirect names a token, and answers the retryable secret-store refusal when the listing fails. A dispatch lease carries the run's stored end and lifetime cap. Queue promotion judges a person's runs under each launch's own context choice. A queued start whose final state read fails ends the run through the failure path and frees its slot. An agent config report larger than its byte cap counts as invalid. The run-limits sweep reads live runs in pages.
- A unit admin's governance check now resolves the walls of the one unit it scoped and composes nothing for a home outside their units. An image request is approved only while the requester's default context is still the unit it was made on. A failed organisation check names a canary token it could not revoke, in its answer and its audit row. The Azure DevOps token sweep re-reads a paused run under the run's token lock before it revokes. A failed Azure DevOps disconnect records the step that failed in its audit row, and the credential store's own error text stays in the server log. Deleting a governance unit is refused with `governance_unit_has_live_runs` while runs that have not ended were launched under it, and a run still going whose unit is gone is refused terminal, exec, desktop and UI entry and credential delivery until it ends. A revive is not fenced against the delete: a run revived while its unit is being deleted can stay live with those doors shut until it ends. The elevation expiry sweep writes each event in the transaction that deletes the membership, and the event names the approval and ticket that granted that row (migration `0708`). A live run whose governance profile is gone refuses terminal, desktop and UI entry.
- **SCIM, the console token exchange, the audit spool, the model-host deny guard and the boundary preview now settle their edge cases.** A SCIM externalId is checked against the locked identity row, and a PATCH or PUT that deactivates a person commits the deactivation and its pending cutoff step with the projection, so the sweeper can finish it. The console-issuer token exchange writes a `delegation.exchange` failure row naming the step when its own read or write fails. A torn audit-spool quarantine tail is separated before the next moved line. A permanent deny that cannot read the site configuration is answered with a server error, or retried at the next boot. The boundary preview answers a server error when the stored boundary cannot be read. A model-provider endpoint sign-in state is used once across replicas and restarts, recorded in `endpoint_oidc_spent_states` (migration `0709_endpoint_oidc_spent_states`, granted to every role granted `UPDATE` on `agent_runs`, other than its owner).
- Run continuation and desktop sign-in checks agree across replicas. Moving a run's end later, renewing a service's lease and an owner's resume ask the pool checks a revive asks (the owner's pool use policy, a remote-hosted runner's people policy and the run's runner staying in its pool). A profile's `own_image` confinement floor counts the images an adopted run declares in `workload.containers`. A VM run's sign-in resume is recorded before the guest is asked to continue the agent (migration `0710`), so a pause whose resume was acknowledged but whose mark could not be cleared is reported as unconfirmed (`pause_unconfirmed` on `GET /runs/{id}/desktop/sign-ins`, which the run page shows as Retry the resume) and a pause stops the guest again before it answers paused. A desktop sign-in end works only until the deadline its claim stored, and another replica counts the claim as held for 30 seconds past it. The sign-in sweep reads open sign-ins a page at a time and ends up to eight at once, so one slow sandbox does not hold the pass. A kept machine's expiry is judged on the database's clock at admission, at the claim and when the expiry delete starts. A non-owner recheck reads the capability grants once, and a revive refused because its owner authority or runner pool membership cannot be read writes one `run.revive` denied row with the returned reason.
- A workspace scan that prunes a directory below its depth limit now reports low confidence and marks the profile for review. Excluded vendor directories do not lower confidence.
- **A runner spool append that is cancelled while it waits to commit now returns with its own context's error, and the other appends in the same group commit still get their own outcome.** A batch already taken off the queue finishes while any of its callers is still waiting.
- On a registered runner, a session's authority is renewed only when its owner's status was read as active: while the owner check fails, a session ends at the deadline its last confirmed read set, and sessions of owners whose check answers stay online. A runner's forwarded output opens are bounded across runs: at most 256 runs are tracked and 16 launcher lookups run at once, and an open beyond either is answered capacity for the runner to retry.
- A Microsoft Entra directory search returns an authentication error when Graph answers 401 to the service-principal read, and the next App Role search reaches Graph again once the credential works. Only a 403 (the missing `Application.Read.All` permission) leaves App Role suggestions out.
- A run's Azure DevOps token state is saved only while the run's masking manifest exists and is not fenced, so a person's erasure and a save always meet on the manifest row and the erasure leaves no token row. A run that started before runs kept a masking manifest has no new Azure DevOps token created for it: the request is refused with `ado_pat_run_unmasked` before Azure DevOps is asked, and the run must be started again.
- The egress proxy answers a budget hold request whose directory sync failed with no answer, as it does for a live deny list, so wardynd probes and re-sends; a request refused for its deny list leaves the budget hold unchanged. A malformed `llm_upstreams` URL is named by its vendor alone in the config error. The config loader requires exactly one JSON object. A literal IP that a live or wildcard deny covers keeps no private-address exception. A model gateway name with several addresses is dialed through all of them in order. Loaded-config report retries wait a random time within the capped backoff. A gateway access cut seen by one token holder stops every holder of the run.
- List source credentials are checked against their expiry at the point of use: an Azure DevOps read stops with `credential_expired` once the version expires, before each request, and an activation of a version that expires while it waits is refused. An answer with no file content fails a credential check, and each replica masks live credential values without reading pending changes. A staged or active version whose secret is missing is recorded as a failed read.
- Egress: a model provider's extra gateway header is refused as a credential when one of the words in its name, ignoring case and one trailing `s`, is `key`, `token`, `secret`, `auth`, `password`, `cookie`, `credential`, `authorization`, `authentication`, `authenticate` or `oauth`, or one of `apikey`, `authkey`, `accesskey`, `authtoken`, `accesstoken`, `secretkey`, `privatekey`, `clientsecret`, `sessiontoken`, `refreshtoken` and `bearertoken`, or when a word ends with `password`, `passwd`, `token`, `secret`, `credential` or `cookie`. A name is cut into words at every character that is not a letter or digit, between a letter and a digit, and at camelCase steps, read as the admin wrote it on save (the saved name is in canonical case). So `X-Password`, `X-Api-Key`, `X-ApiKey`, `X-APIKEY`, `X-DbPassword`, `x-dbpassword`, `x-usertoken`, `X-SessionCookie`, `X-AuthToken`, `x-authkey`, `X-Authorization`, `X-Oauth-Code`, `X-Passwords`, `X~Password`, `X-Key2`, `X-OAuth2Token` and `X-PortKey-Provider` (camelCase makes `Key` a word) are refused, and `X-Monkey`, `X-Keyring`, `X-Turkey`, `X-Author`, `X-Authority-Id`, `X-Tokenizer-Version`, `X-Monkey2`, `Pass-Word`, `X-Stack-Eyes` and `x-portkey-provider` are accepted on save, loaded and sent. The same rule runs on save, on config load and at proxy startup; a config already stored that holds a name matched only by the `passwd` ending loads, and the proxy skips that header at startup.
- A macOS VM run that fails to prepare, and an agent start that fails, now tell the run's owner a fixed reason: transport errors and guest output stay in the server log. A start whose exec ran but could not be tracked has its own hint. The stage writes around a macOS VM's preparation run inside its time budget, and its failure cleanup has a budget of its own. Recovery of an interrupted macOS VM preparation ends the run only while its stored row still says the preparation is running. Azure DevOps run tokens: a renewal that finds the sign-in ended returns no token; the first token is created only while the stored run is still live; an unrecorded token is revoked on a bounded context of its own; a run past its recorded end gets no new token.
- **The egress proxy's run-token renewal and audit paths are tighter.** Renewal and recovery log a failure's status and never its response body, and the termination message redacts the run token and the recovery key. A gated proxy installs a renewed token only when its gate accepts the renewal, and a gate that opens or reopens wakes the renewer when it next pauses. A token reply is limited to 16 KiB and must carry an unexpired token. The Git broker's offline age never shrinks when the wall clock is set back. The refusal-only DNS listener closes its accepted TCP sessions when it stops. A response that closes the connection and has a head too long to read is refused with a 502.
- The egress proxy's upstream handling is bounded and exact. The HTTP/2 peer memo holds at most 4096 hosts. A request answered with HTTP/2 on a connection that did not negotiate it is sent again over HTTP/2 only when repeating it is safe (a GET, HEAD, OPTIONS or TRACE, or a request with an `Idempotency-Key` header), and a request body the transport is given is closed once, whether the request is answered, fails or is resent. A resend refused by `egress.tls.post_quantum` is answered as that policy's `403` and decision. A username-only upstream proxy URL sends `user:` as its Basic credential. The parent proxy's CONNECT reply head is limited to 64 KiB, and one deadline covers the dial, the CONNECT write and the reply, ended at once by a cancelled caller.
- `GET /api/v1/tokens` pages by `?limit=&offset=` like the other lists: `X-Wardyn-Truncated` says another page follows, which starts at `offset` plus `limit` (a page can hold fewer rows than `limit` when owners are refused), and `wardyn session list` and the console read every page. A role-mapping type change retires only the live tokens that carry the old type and name the value. `/healthz` answers inside the Helm startup probe's one second when the store stalls. A tool rule the ceiling strengthens shows in a run's overrides as clamped only. A placement reads limits and usage for its candidate runners alone. A run's secrets-as-value list is built from all of the run's placement rows. A run's policy view lists changes to `data_out`, `recording` and `push_rules`.
- A request body that stops arriving on a run's proxy listener is cut after 5 minutes without new bytes, counted from the start of the body read (a held request's wait does not count), as it already was on an intercepted connection; an upload that keeps sending is never cut.
- A live egress edit on a runner that cannot narrow in place is not refused by the owner's later placement (including allowed macOS bases), component, model provider, boundary floor or recording-only denies. The edit only narrows, so its revive skips those walls, keeps the owner's denies re-asserted over the edited config, and lists `admission_walls_skipped` on its `run.revive` row. Any other revive keeps every wall.
- Approvals and sign-in holds now count and write what each raise needs, once. A held push's approval, its path list and its `approval.push_paths.record` row are written in one transaction, and the run's limit of 32 lists charges only a new approval: the same push raised again at the limit answers its PENDING approval, and the raise no longer answers `push_path_list_count_unavailable`. The Azure DevOps limit of 16 escalation and consent requests per run counts only a new request, under the run's lock, so a repeated ask finds its PENDING request. A sign-in capture reads only the pending requests its owner, provider or component can answer, 100 at a time. An approval rule's dry-run decide ends when its caller goes away.
- A `bedrock_sso` run dispatched by 0.11.2 or 0.11.3 keeps its Bedrock access after the upgrade. Its grant records no AWS access portal, and its credential resolve was refused `scope_changed`. It now resolves while the session served is one for the provider's current portal, the rule a launch applies. A grant that records another portal is still refused. Such a grant follows the provider's portal: after an admin moves it, the resolve is refused `scope_changed` until the run's owner signs in at the new portal.
- A server AWS sign-in (`WARDYN_AWS_SIGNIN=server`) is steadier. The account and role list reads four accounts at a time, and reads a page AWS throttled or failed on its side (`429`, `5xx`) up to three more times with backoff. Once `WARDYN_AWS_SIGNIN` is `sandbox`, a pending server sign-in's `GET` answers `none` and its choice `409`, and nothing is redeemed or stored. A sign-in replaced on another replica answers `none` there too. A second choice for a different pair answers `409` instead of `204`. A person may start 5 server sign-ins at once, then one every 12 seconds per replica; past that, a start answers `503` `signin_busy`.

### Security

- **SCIM group reads list only the endpoint's own people.** `GET /scim/v2/Groups/{id}`, a filtered group list and a group change's answer leave out members another issuer or tenant provisioned. A group `DELETE` still removes every member of the group: on a deployment whose SCIM issuer or tenant changed, or that shares its database, it also removes the other issuer's members.
- **An egress list's GitHub file read now goes through the list fetch's address guard.** The read uses a GitHub App minter of its own whose requests are https only, refuse a host the boundary's `denied_domains` deny and any address the guard refuses, and read the boundary and the site's internal hosts at each request. Token mints, branch lists and ruleset checks keep the daemon's default transport.
- **The egress proxy is stricter about held host calls, audit reservations and its in-cluster deny set.** A proxy config with an extra container route on a host that a `hold` or `approve_each` host rule names is refused at load. A must-record reservation counts only a 2xx from the reserve route itself and never follows a redirect. Only `GET`, `HEAD` and `OPTIONS`, spelled exactly so, skip a reservation, and a reservation names the method as sent. A hard-deny CIDR written in IPv4-mapped form now denies the IPv4 addresses it names. A credential hold's approval poll reads a bounded answer and ends only on three 404s in a row. A request whose own hold time runs out no longer takes the hold's one timeout row. An exact request body that cannot be read is recorded with a fixed cause.
- Approval decisions: a host rule hold now needs the host's `egress_host` grant from its owner, `unit_admins` and `group:` deciders, as an `egress_domain` approval does. Four-eyes now also counts a decider whose session email matches the run author's sign-in email as the author. When several approval rules match, a `dry_run` rule writes its would-approve row and the first `enforce` rule by name decides. While only a person's `until` allow lifts their deny of a host, a rule approves it `once` only. Under `WARDYN_IDENTITY_NARROWING=audit`, a decider grant that could not be read writes `approval.authority.alert` with `unchecked`. The person holding a take over can hand it back after their entry is withdrawn, and a take over answered after its hand back ends its recording pause.
- Deleting a stored credential keeps its values masked for the same time on every replica, one started after the deletion included: until the grace after the deletion, or after a token's own expiry when that is later.
- Host rules and policy stamps: a request path that matches a `hold` or `approve_each` rule's path only when case is ignored (`/Admin` against a rule on `/admin`) is now refused, as one matching a `deny` rule's path that way already was, since some servers ignore case. Once a run's egress was edited in place, a row its proxy sends under a run token that proxy held across the edit carries `policy_digest` `unknown`, since that token does not say which of the two policies the row was made under.
- `GET /me/capabilities` lists only the allows the caller holds: an allow matched solely by an email that sign-in does not vouch for is left out before the page is cut. The forwarded-address chain from a trusted proxy is read from the right and ends at the first untrusted address, so entries left of the client never change the recorded client or proxy peer. The first readable NetworkPolicy verdict after an unreadable boot read writes a `k8s.netpol.fail` audit row when it is `unenforced` or `acknowledged`. A person's OIDC disconnect asks the authority to revoke their token after the site-config lock is released.
- **Secrets, session budget, SSH and relay checks.** On the secrets routes an `?owner=` that is present but blank is answered 422 for an operator and 403 for a member, and only an absent `?owner=` means the caller's own namespace. A replica whose first site-config read has not answered uses a zero open-session budget until a read does, and then the site's value or the 30-second default. A support helper's SSH exec, forward, sftp and sync completion rows carry `support_grant` and `entry: support`. The browser relay's limit watch feeds a read with no answer into the session budget and ends the relay with the budget's ended row once nothing has answered for it. A direct co-sponsor add is admitted again against the sponsor cap when the locked identity has it on. A `PATCH` that turns `sponsor_cap` on commits only against the co-sponsors it checked, and a request that finds them or the cap changed answers `409` `service_identity_sponsors_changed`.
- On the Docker runner, a Vault (`CC3`) runtime pin other than `kata` or `krun` resolves only to a runtime registered under that exact name (a member of either family is pinned by its full name), and the removal of a run's resolver volume after a failed create runs on its own 30-second deadline.
- Azure Key Vault: `https://<vault>.vault.azure.net` and the same URL with `:443` name one vault, in key identities and in the pointers a row records; a pointer written either way is read, and any other port is a different vault. A signing-key version disabled at the vault is refused by every replica within a minute. A replacement the vault stored without confirming it is reported as a partial save, so the row names it and its revision moves; when the outcome cannot be read, the error says it is unknown.
- A Vault Transit key is accepted at boot only when Vault refuses a wrap presented under another row's associated data as a failed authentication; any other answer to that check (access denied, a missing key, another error, a reply that is no data key) stops boot. Vault words that refusal "message authentication failed"; a backend that words it differently, such as an HSM-managed key or a proxy that rewrites response bodies, makes 0.12 refuse the key service at boot.
- The content-scan detector service receives span text only at its configured URL: a redirect from it is refused and counts as a detector error under `on_scanner_error`.
- The runner's decision sink admits at most 64 connections at a time that have not finished their hello. A connection past the bound is closed unread, and a slot returns the moment its hello ends, however it ends, so sessions already established are unaffected.
- An egress refusal row records `by`, `refusal_reason` and the policy layer only for a documented combination: each source has its own reason tokens, and `layer` and `layer_name` ride a policy-decided refusal only, with a unit name only beside the unit layer.
- A model gateway URL with an IPv6 zone identifier is refused, and its validation errors name the problem without repeating the URL. A list source's refresh writes one more audit row when its failure class changes during an outage, and a unit's list binding reports the current `failure_class`.
- A background Claude Code run whose tool approvals governance put on hold (a profile's tool rules, autonomy level L1, or `harness_inner_walls.approvals: wardyn` or tool rules an admin wrote into its policy or into the organisation's agent rules) needs its managed settings: on a runner that does not deliver managed files, or cannot vouch for them (krun), it is refused with a sentence naming the cause and what to change, at create and Review with `422` `managed_settings_undelivered` when the runner is known, at dispatch for a run that waited for a slot, and when a moved run's destination is such a runner. A hold the person chose, including rules in their own inline policy, still launches there with the warning.
- A person's own MCP server is keyed `own-<name>` in a run, so its tools are `mcp__own-<name>__<tool>`, and saving an organisation MCP server whose name gives a key starting `own-` answers `409` `component_name_conflict`. Once every organisation MCP server saved earlier with such a key is renamed, an organisation's tool rules name only organisation servers. A run created with a rule of the person's own, on a harness or in their walls, that names one of their servers by its key without `own-` gets a warning naming both names. Until an organisation MCP server saved earlier with an `own-` key is renamed, a run that attaches a person's own server with that key is refused `409` `component_name_conflict`.
- Registering a console portal (`POST /api/v1/admin/delegates` with no `issuer`) is now held for a second super admin when `WARDYN_GOVERNANCE_SECOND_HUMAN` is on, as an issuer portal's registration is: the answer is `202` with the pending change and the portal's credential once, and the portal exists only once another super admin approves. The break-glass admin token still registers it at once, with a `governance.change.bypass` row. With the switch off nothing changes.
- **Egress writes, workload restarts and live edits hold to what authorized them.** A direct `PUT /governance/egress-baseline` and a direct list-source `PUT` or `DELETE` commit with their own audit row, and with the `governance.change.bypass` row for a break-glass write, on one transaction: a row that cannot be written leaves the change unmade. A person who restarts a service identity's workload through their own sponsorship of it must still hold that sponsorship when the restart is written and when its run is inserted. A live egress edit is answered `409 egress_edit_in_progress` while another edit's start is pending on any replica, and `GET /governance/list-sources` reads each source and its credential versions from one snapshot.
- A run whose site names an upstream proxy that cannot be resolved is refused: a dispatch fails the run and a revive answers `409` `upstream_proxy_unresolved`, with a fixed sentence that names the setting to fix and never a secret's value.

### Documentation

- **The Kubernetes agent-sandbox page says what to do on a controller reporting `v0.6.x` to `v0.9.x`.** Upstream published no release with those numbers; it went from `v0.5.6` to `v1.0.0`. The page now says Wardyn's behaviour follows what the cluster serves, and how to read that and reach `v1.0.9`. Wardyn has not run the upgrade itself.

### Known issues

- The agent images still carry git `1:2.47.3-0+deb13u1` and the other Debian trixie packages (libexpat1, libacl1, libattr1 and libsasl2-2) whose HIGH CVEs the 0.11.0 agent image scan reported with no fixed Debian version. libexpat1 is the one named by CVE-2026-137992, a denial of service through repeated attribute declarations in a crafted XML document. The Debian security tracker lists no fixed version of expat for bookworm, trixie or unstable; the upstream fix is merged but not yet in an upstream release. The agent image builds run `apt-get update` and `apt-get upgrade` to install available Debian package updates. The standard agent images run git as an unprivileged user, but a vulnerable git process can still reach the files and services available to its run; the isolation boundary depends on the run's confinement class. The Wardyn control-plane images (wardynd, wardyn-proxy, wardyn-runnerd) do not contain git.
- An Azure Key Vault secret write whose reply is lost and that is then retried can leave an extra enabled version of the secret, and when Key Vault does not confirm a write, the new value may already be served even though the save reported a failure (#4595). The issue is open. The fix is planned for 0.12.0.
- The 0.10 line is end of life: it gets no further fixes, security fixes included, and the nightly scan of published images no longer covers it. Upgrade to 0.11.x or later.
