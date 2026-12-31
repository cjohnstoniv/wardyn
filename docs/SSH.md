# SSH gateway

`wardynd` can serve native SSH directly into a running sandbox's tmux session — the same one the browser terminal (run detail's "Live terminal" / `wardyn attach`) shows.

- It authenticates registered **public keys only** (no passwords) on its TCP port and is **owner-only**: a human may SSH into a run they created. With `WARDYN_SSH_TICKETS` on, the CLI also connects with no registered key, through a single-use ticket (see [SSH tickets](#ssh-tickets)).
- A super admin's key reaches a run only when it has no personal owner (an operator-owned service or local run); it opens no shell in a person's run (`run_owner_only`, #1476). That admin carve-out is a bounded-stale stamp, not a live role check; see [Bounds](#bounds) for the ceiling that comes with it.
- The gateway is off by default. It exists only when `WARDYN_SSH_LISTEN` is set — see [docs/ENV.md](ENV.md) for both variables (`WARDYN_SSH_LISTEN`, `WARDYN_SSH_ADVERTISE`). With it unset there is no listener and no new attack surface: the daemon does not even generate a host key.
- Recording has limits: see [Recording](#recording). The [glossary](GLOSSARY.md) tells the SSH gateway apart from the other gateways, proxies and brokers in and around Wardyn.

## 1. Register a public key

With SSO (OIDC configured):

1. In the User view sidebar, open **Settings** (`/account`).
2. Choose **Add key**.
3. Paste your public key. The console never asks for a private key, and the server refuses a pasted one with a specific error.

- A key registered against your SSO session lands under your OIDC `sub`, the only principal the gateway's owner check (below) matches against a run you created.
- A key added here is capped: it never carries the admin override, even for a super admin. See [Bounds](#bounds).

An admin key reaches only runs with no personal owner. To register one (super admins only):

1. In the Admin view, open **Settings**.
2. Under **Admin SSH keys**, add the key. It is stamped `admin`, but that stamp opens only runs with no personal owner.

- There is no break-glass key into a person's run: until the owner-consented support session (#1509) a super admin who needs one asks its owner.
- Kill, approve, policy, grants, revoke and audit stay with the admin.

**Admin-token / no-SSO / CI deployment only** — the bearer-token request registers the key against the shared, non-human `admin-token` principal, not any human's own identity:

```sh
curl -sf -X POST "$WARDYN_URL/api/v1/me/ssh-keys" \
  -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN" \
  -d '{"name":"laptop","public_key":"'"$(cat ~/.ssh/id_ed25519.pub)"'"}'
```

- With OIDC configured, `POST` from a bare admin token 422s for exactly this reason instead of silently writing a key that can never authorize anyone's run — use the console (above) instead.
- A key already stored under a reserved principal (`admin-token`, the local operator seat, a `device:` name) is refused at the gateway while OIDC is configured; without OIDC it keeps working.

### Rules for every registered key

- The key is scoped to **your own principal** — there is no admin view of another human's keys, and `DELETE` on a key you don't own 404s exactly like a nonexistent one (no existence leak).
- The fingerprint returned (and shown in the console) is the `SHA256:…` form `ssh-keygen -lf` prints; it is **public by design** — it identifies the server/key, it authenticates no one, so showing it is not a disclosure.
- Registration is first-come, first-served, max `20` keys per principal, and a duplicate add (`POST` of a key already registered — by you or by someone else) 409s with a deliberately generic message:
  - it does not confirm the key exists under a DIFFERENT account, only that this exact `POST` didn't take.
- The quota is checked before the duplicate check: a caller already holding 20 keys gets the `422` quota refusal for any otherwise valid add, a duplicate included.

### Reclaiming a squatted fingerprint

> A direct-SQL registration that sets `role='admin'` must also set `role_checked_at = now()`, or the gateway refuses the override as never-checked (`admin override stale`). The API registration path stamps it for you.
> A key registered before migration `0046` has no `role_checked_at` and reads the same way. Its owner logs in again, or deletes and adds the key again, to refresh it.

- The fingerprint primary key is **global** — correct for auth, since a key
  must map to exactly one principal, never two.
- That means it is also, by construction, possible for someone else to register a public key you also hold before you do (e.g. a key whose public half you've posted somewhere, like a GitHub profile).
- After which your own `POST` 409s indefinitely.
- The API never confirms who holds it, so there is no self-service resolution.
- Once the rightful owner is verified out-of-band, an admin or `security_admin` can free the slot with `DELETE /people/{principal}/ssh-keys`, which removes every key that person registered and is audited as `ssh_key.delete`.
- To remove one fingerprint only, an operator can delete it at the database directly:

```sql
DELETE FROM ssh_public_keys WHERE fingerprint = 'SHA256:...';
```

- The freed fingerprint can then be re-registered by anyone — including,
  again, whoever squatted it — so pair this with actually identifying who the
  key belongs to, not just running the query.

### Revoking access during an incident

- A per-user API token can register an SSH key through `wardyn ssh-key ensure`.
- Deleting that token alone leaves the key registered.
- Revoking the person's
  sessions with `wardyn session revoke --sub '<subject-or-email>'` also revokes
  their API tokens and removes their registered SSH keys.
- `--all` applies those
  three actions deployment-wide, including the calling admin's credentials.
- A registration already in flight cannot escape that cutoff: registration time
  is stamped before reading the request body, and SSH authentication and new
  channels check it against session revocation.
- A fresh sign-in can register a
  new key after the cutoff; revocation does not disable the account.

For incident response or offboarding:

1. Prevent further sign-in or key registration through the deployment's
   identity/access controls.
2. Revoke the person's sessions and check the result.
   - A `500` can mean the
     named session cutoff succeeded but a token, canonical-subject cutoff or
     SSH-key operation failed; the
     `session.revoke` audit records `tokens_revoked` and `ssh_keys_deleted` for
     the completed work.
   - Resolve the failure and retry.
3. To remove only SSH keys, an admin or `security_admin` can call
   `DELETE /api/v1/people/{principal}/ssh-keys`.
   - Percent-encode the principal
     as one path segment.
   - The route resolves a known subject or email and
     returns `200` with `{"count": N}`.
   - An unresolved email or ambiguous name is `422`;
     a lookup or deletion failure is `500`.
   - Owners can remove individual
     keys through **Settings** (`/account`), `wardyn ssh-key delete <fingerprint>`,
     or `DELETE /api/v1/me/ssh-keys/{fingerprint}`.
4. End existing access with `wardyn run kill <run-id>` and verify teardown
   succeeded.
   - Include operator-owned runs reached through an admin override.
   - Key deletion refuses new authentication, and new `session` or `direct-tcpip`
     channels, at once. An established connection is checked again at every
     keepalive (30 seconds) and closed at the first one after its key is gone,
     which ends its open shell, transfer or forward.
   - While the key store cannot be read, the connection stays up until the
     site's session budget is spent, then closes. Killing the run is still how to
     stop the work running in it.
5. Erase the person's stored credentials with
   `DELETE /api/v1/people/{principal}/credentials` and follow the
   [workspace and drive offboarding procedure](operations/ownership-and-offboarding.md).
   - Disabling sign-in and deleting SSH keys do not erase stored model or forge
     credentials or reclaim workspace data.

- The gateway rechecks the authenticated registration before each new channel.
- A missing, changed, cut-off or unreadable key is refused; an unreadable
  session cutoff also refuses access.
- Registering the same public
  key again does not restore an old connection.
- Admin override role, cap and
  freshness checks apply at this point too, and so does the owner rule: an
  override connection on a run that is not operator-owned is refused.
- `WARDYN_SSH_ROLE_TTL`
  bounds only the admin override (the operator-owned carve-out), not
  access to runs the key's principal owns.
- The `ssh_key.add`, `ssh_key.delete`, `session.revoke`, `ssh.authenticate` and
  `ssh.channel.reject` events identify registrations, completed revocations and
  refused access; see [Audit actions](AUDIT-ACTIONS.md).

## 2. Connect

- A background task has no SSH access. The SSH client sees only `Permission denied (publickey)`; the background-task reason (`run_background_only`) is in the failed `ssh.authenticate` audit row (the gateway writes no server-log line for it). A channel opened on an already-open connection answers with the background-task refusal text.

- The run detail page's "Attach from your terminal" card shows the exact
  command for a run you own while it is RUNNING:

```sh
ssh <run-id>@<advertise-host> -p <port>
```

- Or let the CLI assemble it: `wardyn run ssh <run-id>` reads the gateway's
  address off `/healthz` and execs your local `ssh(1)` against it, so there is
  no connect string to copy.
- It refuses a plain-http, non-loopback `--url` in every mode, before it reads `/healthz`; use `https://`.
- With SSH tickets on it connects with no key, through a ticket of its own that opens a terminal only ([SSH tickets](#ssh-tickets)). `--print` and `--config` show its `ssh-proxy` form; `--json` and `--key` keep the key form.
- `wardyn run ssh --print <run-id>` emits that command
  instead of running it (for a script or a demo) and `--config` emits the
  `ssh_config` block below — both byte-identical to what the card renders, tickets aside.
- It is a separate command from `wardyn attach`, deliberately: `attach` mints a
  single-use ticket with your configured token (`WARDYN_TOKEN` or
  `WARDYN_ADMIN_TOKEN`) and carries it over a WebSocket.
- It is the same door the
  console's own terminal uses, so a member needs no admin credential to attach
  to a run they own; `ssh` carries your registered public key over the real
  SSH protocol instead.
- `<run-id>` is the SSH username — the gateway has no session cookie to
  carry it any other way, so the run id is the addressing, the same way a
  hostname addresses a machine.
- `<advertise-host>` is whatever the operator set
  `WARDYN_SSH_ADVERTISE` to (shown on `/healthz`); it is advisory copy only —
  changing it does not move the listener.
- Or drop this in `~/.ssh/config` (the card's collapsible block, copyable
  as-is):

```
Host wardyn-<run-id>
  HostName <advertise-host>
  Port <port>
  User <run-id>
  ProxyCommand <proxy-command>
```

- The `ProxyCommand` line is there only when the operator set
  `WARDYN_SSH_PROXY_COMMAND` (shown on `/healthz` as `ssh.proxy_command`; see
  [SSH on a 443-only estate](operations/ssh-443-only.md)).
- With it, `--print`
  emits `ssh -o ProxyCommand='<proxy-command>' <run-id>@<advertise-host> -p <port>`,
  `--json` carries it as `proxy_command`, and `wardyn run ssh` connects through
  it only with `--advertised-proxy`:
  - it is a command from the deployment that
    runs on your computer, so without the flag the CLI shows it and stops.
- Verify on first connect: the card also shows the host key fingerprint
  (`ED25519 SHA256:…`).
- Check it against what your client prompts before
  trusting a new host, same as any SSH server — the fingerprint is
  `ssh-keygen`'s own presentation, nothing custom.
- A stopped or SSH-disabled run shows no card at all — there is nothing to
  connect to, and no "try anyway" affordance that would just fail.
- **Where a channel starts.** An interactive shell joins the run's shared terminal session, in whatever directory
  that session is in now.
  - A command (`ssh <run-id>@<advertise-host> -p <port> <command>` or `wardyn run exec`) tries to start in `$HOME`,
    and an sftp session starts in the sandbox account's home directory. If that directory cannot be entered, they
    keep the image's working directory. Give paths under `/home/agent/work` in full.

### Exec, forward and editor from the CLI

- `wardyn run exec <run-id> -- <command> [args...]` runs one command over the gateway and exits with its status.
  - Each word after `--` reaches the sandbox as one argument.
  - For a pipe or a redirect, run a shell: `wardyn run exec <run-id> -- sh -c 'make test | tail'`.
  - With no SSH key, or with the gateway off, `POST /api/v1/runs/{id}/exec` runs one command over HTTP ([sdk.md](sdk.md#running-a-command-in-a-run)).
    - It is not part of the gateway, so it stays on when `WARDYN_SSH_LISTEN` is unset. Leaving `exec` out of `WARDYN_SSH_CHANNELS` turns it off.
    - Its per-run controls are a `data_out` rule other than `allowed` and `deny_interactive`, which each refuse it, and `deny_task_mode_exec`, which refuses it on a background-only run. Unlike SSH exec, it takes a background-only run, though that run has no SSH access.
    - Like SSH exec, its output is neither masked nor recorded.
- `wardyn run forward <run-id> [<local-port>:]<sandbox-port>...` is `ssh -L` to the sandbox's loopback ([section 4](#4--l-port-forwarding)), bound to `127.0.0.1` here. With the gateway off it goes through the organisation when the operator has turned on `WARDYN_ATTACH_FORWARD` ([sdk.md](sdk.md#forwarding-a-port-through-the-organisation)), and stops with one line otherwise.
  - On the gateway path it reconnects when a forward that was up ends (`--reconnect=false` runs ssh once); see [Long forwards](operations/ssh-443-only.md#long-forwards).
- `wardyn run editor <run-id>` writes the run's `Host` block to `~/.wardyn/ssh_config`, asks before adding `Include ~/.wardyn/ssh_config` at the top of `~/.ssh/config`, then opens VS Code Remote-SSH. Keep that `Include` outside any `Host` or `Match` block, or ssh will not find the run's host.
  - `--dir` picks the sandbox folder (default `/home/agent/work`).
  - The setting in [VS Code Remote-SSH](#5-vs-code-remote-ssh) is required.
- `exec` and `editor` need the gateway on; `forward` needs it or `WARDYN_ATTACH_FORWARD`. All three need a key on your account when they use the gateway, unless SSH tickets are on ([SSH tickets](#ssh-tickets)).
  - With the gateway off `exec` and `editor` stop with one line saying the operator has not turned SSH on, and `forward` does the same unless `WARDYN_ATTACH_FORWARD` is on.
  - With no registered key they stop with one line naming `wardyn ssh-key ensure`. They never create a key.
  - An advertised ProxyCommand runs only with `--advertised-proxy`, as for `wardyn run ssh`.
  - `editor` writes that ProxyCommand into `~/.wardyn/ssh_config`, so VS Code and any `ssh wardyn-<run-id>` run it on your computer on every connection until you remove the block.
- An operator can limit the gateway to some kinds of channel with `WARDYN_SSH_CHANNELS`: any of `shell`, `exec`, `sftp` and `forward`, all four when unset. A command that needs a kind that is off stops with one line before it dials. `sftp` also covers `wardyn sync`, and `exec` also covers `POST /runs/{id}/exec` ([ENV.md](ENV.md#wardyn_ssh_channels)).
- On the key path, when `~/.wardyn/id_ed25519` (made by `wardyn ssh-key ensure`) exists, `wardyn run ssh`, `exec` and `forward` offer it with `-o IdentitiesOnly=yes` and `editor` writes it into the `Host` block; otherwise ssh offers what your agent holds. `--print` and `--config` never include it.
- With the gateway off, `wardyn run forward` through the organisation takes a forward ticket for each connection, so it holds none of the run's terminal sessions.
- **Known limit (Windows).** On Windows the CLI quotes the `ProxyCommand` line by the Windows argument rules, and a unit test pins that quoting on every platform. It has not been run with Windows OpenSSH (`ssh.exe`). If a ticket connection does not start on Windows, run the command again with `--key`.

### SSH tickets

With `WARDYN_SSH_TICKETS` on (`/healthz` reports `ssh.tickets`), `wardyn run ssh`, `run exec`, `run forward`, `run editor` and `wardyn sync` reach a run with no registered key.

- **One ticket per connection.** Each connection takes a single-use ticket of its own purpose that lives 30 seconds, from `POST /runs/{id}/attach/ticket` ([sdk.md](sdk.md#ssh-over-an-attach-ticket)), and reaches the run through `GET /api/v1/runs/{id}/ssh` over the HTTPS API.
  - `--key` on each command keeps your registered key. With tickets off, nothing changes.
- **The ticket stays out of sight.** It is never on a command line, in a URL, in `ssh_config` or in any output.
  - `run ssh`, `exec` and `forward` mint it and start ssh with `ProxyCommand <wardyn> run ssh-proxy <run-id> --for <command> --url <server>`. The proxy sends the ticket in a header and clears it from its environment before it dials.
  - Connection sharing is off (`ControlMaster=no`), so every connection runs the proxy.
  - `wardyn sync` dials the door from its own SSH client, and the ticket stays in its memory.
  - The CLI passes the ticket to ssh(1) in its child environment. That is acceptable because the ticket is single-use, lives 30 seconds and is spent before any SSH byte, so a copy read later is worthless. For this case that replaces the rule that a credential in a child's environment is a leak.
- **Editors.** `run editor` writes a `Host` block whose `ProxyCommand` is `wardyn run ssh-proxy <run-id> --for editor`. The proxy takes a new ticket with your sign-in (`wardyn login`) for each connection VS Code opens. The block holds no ticket and no key.
- **Host key.** The gateway's public host key comes from `/healthz` (`ssh.host_key`, checked against `host_key_fingerprint`) over TLS. The CLI pins it in `~/.wardyn/known_hosts` under `wardyn-gateway-<server host and port>`. Every ticket-path command, and the editor's proxy on each connection, rewrites that line, so a rotated key reaches VS Code on its next connection.
- **Each ticket opens only its own channels.**
  - `run ssh` a terminal, `exec` one command, and `forward` only the sandbox ports it names, at most 16.
  - `editor` a terminal, commands, file transfer and `-L`.
  - Plain `wardyn sync` only the sync, and `sync --git` or `--pull-commits` the sync and commands ([section 3](#sync-a-directory-wardyn-sync)).
- **No advertised ProxyCommand.** The ticket path never runs the ProxyCommand the deployment advertises, so it needs no `--advertised-proxy`. With `--key` that consent is asked as before.
- **Who gets one.** Tickets are for the run's owner, signed in directly. A support helper connects with `--key`, and the CLI says so. A portal, a device or a service gets no ticket.
  - With tickets on, a ticket asks the `ssh_key` capability, as adding a key does: a person denied it gets `403` `capability_feature`, and the CLI prints the server's sentence and starts no ssh.
- **How long it lasts.** A ticket connection is re-checked at keepalive cadence. It closes when the sign-in that minted it ends, when the governance profile the run was launched under later denies interactive sessions (`deny_interactive`), or when the check cannot be made. A connection opened with a registered key stays open.
  - On a ticket connection an admin override is bounded by `WARDYN_ROLE_STAMP_TTL` and the sign-in's life, not by `WARDYN_SSH_ROLE_TTL`.
- **For operators.** Turn on `WARDYN_SSH_TICKETS` only after every replica runs this release. With it on, SSH is reachable wherever the HTTPS API is, whatever guards `WARDYN_SSH_LISTEN`.

### Without SSH: `wardyn attach`

`wardyn attach <run-id>` opens the same terminal with no key, no gateway and no ProxyCommand.

- **The path.** One stderr line names it. It is `Attached on this computer (runner <name>)` when the run is on your
  own runner here and the organisation allows local attach (`WARDYN_ATTACH_LOCAL`, on by default). Otherwise it is
  `Attached through the organisation (<host>)`.
- **One admission.** Both paths use the same ticket and the same checks. A refusal is shown as the server gives it,
  and the CLI never retries it the other way.
- **`--via auto|local|relay`.** `auto`, the default, goes through the organisation when local is not possible.
  `local` fails instead. On Windows `local` is refused, because the runner lives in WSL2.
- **`--take-over`** takes the terminal from whoever holds it, audited as `session.takeover`.
- Ctrl-C goes to the sandbox; close the window to detach.

### From a cluster

- Moved to [SSH gateway in a cluster](operations/ssh-from-a-cluster.md).

### SSH on a 443-only estate

- Moved to [SSH on a 443-only estate](operations/ssh-443-only.md).

## 3. sftp

- Native `sftp`/`scp` work unmodified:

```sh
sftp <run-id>@<advertise-host> -P <port>
scp ./local-file <run-id>@<advertise-host>:/home/agent/  -P <port>
```

- The gateway runs the sandbox's **own** `/usr/lib/openssh/sftp-server -e` as
  the subsystem's backing process.
- See [Image contract](#image-contract-byoi) if this 404s.
- **`wardyn-sync`** runs the same `sftp-server` with `-d <dir>`, after `env` requests `WARDYN_SYNC_DIR` (absolute, under `/home/agent/`, no `..`; default `/home/agent/work`) and `WARDYN_SYNC_DIRECTION` (`push` or `pull`), read on this subsystem only.
- After each pass the client sends a `wardyn-sync-pass` request, its own account of the pass. Its laptop deletes join the audit row; a complete pass [releases a held agent](#hold-the-agent-for-a-local-folder). Before each pass the client sends one with `started`; a session that ends with a started pass not yet accounted for records a failure.
  - A refused directory launches nothing; a missing one launches at the sandbox's working directory, so check `RealPath(".")` and use absolute paths.

### Sync a directory (`wardyn sync`)

```sh
wardyn ssh-key ensure                      # once, unless SSH tickets are on
wardyn sync <run-id> ./project [--remote-dir /home/agent/work] [--watch] [--pull [--pull-deletes [--max-pull-deletes N]]] [--git] [--pull-commits] [--max-pull-bytes N] [--json]
```

Rules, enforced by the CLI (the gateway only relays bytes) and not overridable:

- Laptop to sandbox; `--pull` is per run and is the audit row's `direction`.
- Refuses symlinks both ways; a pulled file never gets an exec bit.
- Every `.gitignore` and `.wardynignore` applies both ways, in git's syntax; a `.wardynignore` `!name` re-includes a git-ignored file. Only the laptop's own apply: the sandbox never writes, replaces or deletes one there.
- The organisation's [`WARDYN_SYNC_DENY`](ENV.md#wardyn_sync_deny) patterns apply above every ignore file, which cannot undo them. They bind `wardyn sync` only: `sftp` can still copy any file.
- A laptop delete or rename reaches the sandbox only for a file this sync sent and the sandbox left unchanged. A sandbox edit is kept and listed as a conflict; a file that was only pulled stays, as does one an earlier release sent. An empty, unreadable or ignored laptop directory deletes nothing.
- A sandbox delete removes a laptop file only under `--pull-deletes`, if the laptop copy is unchanged. Deletes are listed first, capped by `--max-pull-deletes` (20; over it, none), and moved into `~/.local/state/wardyn/sync/<run-id>-deleted/` (a path deleted again as `<name>.2`).
- `--git` sends the current branch as a git bundle (no hooks, no config). The sandbox fetches it into a new hook-free repository, or into `refs/remotes/laptop/<branch>` if one exists. A cut-off setup is finished by the next `--git`; if its index differs from `HEAD` it is left, and the error says what to run.
- Stage nothing in the sandbox while `--git` finishes a cut-off setup: it can be silently unstaged.
- With `WARDYN_SYNC_DENY` patterns set, `--git` reads the bundle in a repository of its own. It refuses the branch if a commit adds a path (even one later removed or renamed), or the tip holds one, that matches. The error names that path and pattern. Remove the path from history or change the pattern.
- `--pull-commits` fetches the sandbox's later commits, as a verified bundle, into the laptop branch `wardyn/sync-<run>`, never the working tree. A tip of that branch that the sandbox's history does not contain is first kept on `wardyn/sync-<run>-kept-<commit>[-<n>]`, and the command says so. Both git flags run once, from the top of a work tree.
- Do not check out `wardyn/sync-<run>` while `--pull-commits` runs: its files and index could stay at the old commit.
- Never syncs `.git/`, `.envrc`, `.direnv/`, `.vscode/tasks.json`, `.vscode/launch.json`, `.idea/runConfigurations/`, `.idea/workspace.xml`.
- A file changed on both sides since the last sync is not pulled: the laptop's copy wins and the path is listed. Only a runner's pass back keeps a conflict copy ([hybrid laptops](operations/hybrid-laptops.md)).
- Paths equal under case or Unicode normalisation, and names with invisible characters, are refused. State lives in `~/.local/state/wardyn/sync/<run-id>-<hash>.json`, one for each pair of directories.
- A file is sent as `.wardyn-sync-up-…` and renamed once complete, so a sync cut off midway leaves the sandbox's copy whole. The next sync tries to remove the ones it recorded; any other is refused and never removed.
- A pass keeps at most `--max-pull-bytes` (1 GiB) of pulled files, and never one over 256 MiB. Dropped reads of changing files get about as much again, and count in the pulled bytes. A growing file that arrives cut short is listed. A refused path is listed and the pass goes on.
- It refuses a plain-http, non-loopback server: the gateway address and host key come from `/healthz`.
- With SSH tickets on it needs no key ([SSH tickets](#ssh-tickets)), and `--key` uses the key. Plain sync's ticket opens only the sync subsystem.
  - `--git` and `--pull-commits` take the `ssh-sync-git` ticket, which opens exec as the editor ticket does (any command, for that one connection), because git runs in the sandbox over exec. With exec off, both stop with one line.
- The directory is a start point, not a boundary; the CLI aborts unless `RealPath(".")` is the directory it asked for.
- The sandbox's mtime has one-second resolution, so a same-size edit inside that second is not seen.
- Under a run's [`data_out`](POLICIES.md#data_out) of `review` or `blocked`, the gateway refuses `sftp`, `scp`, commands and `-L` forwards. The shell stays open. A client may print only "request failed" before it reads the reason on the channel; the audit row `run.data_out.deny` carries it.
- `wardyn sync` then only sends: the sandbox's `sftp-server` starts with `-P read,readlink`, and the gateway ends the sync at the first file-content reply. A rename check reads the sandbox's copy, so a renamed file is sent again.
- With `review` or `blocked`, `wardyn sync` still carries file names, sizes and symlink targets out of the run, and an agent chooses them; file contents do not leave. A sftp-server the run's image replaces can hide more in those replies. Turn off interactive access and use a stock image if that matters.

#### Hold the agent for a local folder

`wardyn run --task ... --local-folder ./project` creates the run, waits for its sandbox and syncs the folder in once. With `--wait`, `--timeout` covers that sync and the wait together. The agent starts only after that pass completes, within `WARDYN_LOCAL_FOLDER_SEED_WAIT` (10 minutes) and the run's end. A failed or missing pass fails the run with a reason naming the folder. `wardyn sync <run-id> ./project` can seed it within the wait. Audit: `run.seed.hold`, `run.seed`.

A re-run that gets the same run back (`--idempotency-key`) never syncs the folder. It reports an ended run's outcome, or stops when a live run's first pass is not yet on the audit trail.

Interactive runs, background-only runs, exec-less (krun) runtimes and deployments without an SSH gateway, or whose operator left `sftp` out of `WARDYN_SSH_CHANNELS` (the sync follows it), refuse `local_folder` (`local_folder_unsupported`). A Linux VM sandbox is held and synced the same way, through its guest agent ([Linux VM sandboxes](operations/linux-vm-sandboxes.md#what-a-run-gets)).

On Kubernetes, while a run holds its agent, a sync is refused unless its folder is on a volume the agent's container will mount. Those are the work folder (`/home/agent/work`) of a run with a disk size (`disk_mib`), and drives. A refused sync of the held folder fails the run at once. A Kubernetes runner older than 0.11.0 still copies the folder where the agent never sees it.

`wardyn run exec` and `rsync` are refused on Kubernetes until the agent starts; `scp` over SFTP is not checked, so use `wardyn sync`.

`rsync` works too, over `wardyn run ssh --config`'s `Host` block; add `--chmod=F644,D755` to pull. It applies none of the conflict, collision or size rules, so prefer `wardyn sync --pull`:

```sh
rsync -rt --no-perms --no-links --exclude='.git/' --exclude='.envrc' --exclude='.direnv/' \
  --exclude='.vscode/tasks.json' --exclude='.vscode/launch.json' \
  --exclude='.idea/runConfigurations/' --exclude='.idea/workspace.xml' \
  ./project/ wardyn-<run-id>:/home/agent/work/
```

## 4. `-L` port forwarding

```sh
ssh -L 8080:127.0.0.1:3000 <run-id>@<advertise-host> -p <port>
```

- reaches port 3000 **inside the sandbox's own network namespace** via
  `socat` (a VM: its guest agent's `forward`), the sandbox's own binary.
- The destination is **restricted to the sandbox's own loopback** (`127.0.0.1` / `::1` / `localhost`).
- A macOS VM's Screen Sharing ports (5900-5909) can't be forwarded; open the run's window.
- Anything else is refused before any command runs, with a reason: the sandbox has no other egress.
- Invariant 3 is unaffected: forwarding rides inside the existing sandbox network namespace.
- `-R` (remote/reverse
  forwarding) and agent/X11 forwarding are refused outright — see
  [Bounds](#bounds).
- The forward dials `127.0.0.1` specifically (IPv4) — a service inside the
  sandbox that binds only an IPv6 loopback (`::1`) or a v6-only wildcard is
  not reached this way.
- Bind `127.0.0.1` (or `0.0.0.0`) for anything you want
  to reach over `-L`.
- With the gateway off and `WARDYN_ATTACH_FORWARD` on, `wardyn run forward` reaches the same relay through the organisation, one attach ticket per connection. It keeps the gateway's bounds, so a service identity's run takes no forward, its sponsor included.
- Each connection through a forward is one SSH channel, counted with terminals and commands against `WARDYN_SSH_MAX_SESSIONS_PER_RUN` (8 by default). A browser on a forwarded app holds several; past the limit its new connections are reset and each refusal writes an `ssh.channel.reject` row.
- For forwards that last hours, and through a TLS listener on 443, see [Long forwards](operations/ssh-443-only.md#long-forwards).

## 5. VS Code Remote-SSH

- Add the `Host` block above to `~/.ssh/config`, then Remote-SSH → Connect to
  Host → pick it.
- With SSH tickets on, `wardyn run editor` writes a `Host` block that needs no key: its `ProxyCommand` takes a ticket for each connection ([SSH tickets](#ssh-tickets)).
- **One setting is required first**, in VS Code's
  `settings.json`:

```json
"remote.SSH.localServerDownload": "always"
```

- The sandbox has no internet.
- Its only egress is the wardyn-proxy sidecar under the run's own allowlist, which does not include `vscode-cdn`/`update.code.visualstudio.com`/etc.
- Remote-SSH's default behavior tries to have the **remote host** download its own server binary.
- Inside a Wardyn sandbox that download has nothing to reach and stalls or fails.
- `"always"` makes your **local** VS Code fetch the server and push it
  over the SSH connection instead.
- That is a normal file transfer over the
  tunnel this gateway already provides, which needs nothing from the sandbox's
  egress policy and works identically on every deployment regardless of what
  that policy allows.

### Editors over the gateway

| Editor | What it needs from the gateway | Tested |
|---|---|---|
| VS Code Remote-SSH | Exec channels, an sftp transfer of the server it downloaded, and `-L` to the server's port | The gateway side, on one connection ([`sshgateway_remote_ssh_test.go`](../internal/api/sshgateway_remote_ssh_test.go)) |
| JetBrains Gateway | Exec channels, a file transfer for its backend, and `-L` to the backend's port | Backend half: tested (nightly `ssh-editors-live`). The GUI thin client is not run |
| Mutagen | Exec channels and a file transfer for its agent | Tested (nightly `ssh-editors-live`), with the link below |

- **How they are tested**: the nightly job `ssh-editors-live` runs the real clients in a container against a live gateway (`make test-e2e-ssh-editors`, [`test/editors/`](../test/editors/)). Versions are pinned there by sha256: Mutagen 0.18.1, IntelliJ IDEA 2026.2.3.
  - JetBrains: an sftp upload of the IDE, an exec unpack, the headless `remote-dev-server.sh`, and a TLS handshake with the backend through `-L`. Gateway's GUI thin client is not run.
  - Mutagen: `sync create`, a flush each way, a byte compare.
- **Mutagen finds its agent through `$HOME`.** It runs its agent by the relative path `.mutagen/agents/<version>/mutagen-agent`. Commands start in `$HOME`, as under `sshd`, so it is found. Only where `$HOME` is unset or cannot be entered do they keep the image's working directory and miss it; in such a sandbox, once, before `mutagen sync create`:

```sh
ssh <host> 'mkdir -p ~/.mutagen && ln -sfn ~/.mutagen .mutagen'
```

- **The image must carry** `openssh-sftp-server` for the file transfers and `socat` for `-L` ([image contract](#image-contract-byoi)). Exec channels need only `/bin/sh`. JetBrains unpacks about 6 GB in the sandbox.

- A folder on your computer can also reach a remote sandbox with no editor and no `wardyn sync`: see
  [hybrid-laptops.md](operations/hybrid-laptops.md#a-folder-on-your-computer-for-a-remote-sandbox).

## 6. Other tools over SSH (scripted access)

- Moved to [Other tools over SSH (scripted access)](SSH-SCRIPTED-ACCESS.md).

## Image contract (BYOI)

- The gateway execs these **inside the sandbox**, never reimplementing their protocols:

| Feature | Binary | Invocation |
|---|---|---|
| sftp subsystem | `/usr/lib/openssh/sftp-server` | `sftp-server -e` |
| sftp, macOS VM | `/usr/libexec/sftp-server` | `sftp-server -e` |
| `-L` forwarding | `socat` | `socat - TCP:127.0.0.1:<port>` |
| `-L`, VM | the guest agent | `forward <port>` (`127.0.0.1` only) |

- Wardyn's own build images (`deploy/images/`) carry both.
- A Bring-Your-Own-Image
  run that omits either gets a channel error naming the missing
  binary when that feature is used.
- The interactive shell (plain `ssh` with no `-s
  sftp`/`-L`) is unaffected either way, since it rides the existing Attach/tmux
  path and touches neither binary.
- Install both if you want full parity with
  the built-in images.
- Keep the image's `ENV HOME` equal to the sandbox user's passwd home. An exec channel takes `$HOME` from the
  sandbox environment and an sftp session takes the passwd home, so a mismatch starts them in different directories.

## Recording

> [!WARNING]
> The desktop envelope ships `WARDYN_SSH_LISTEN` on, so every managed laptop runs this gateway. Two halves, in opposite directions: `ssh` **exec** output and **sftp** payloads are **not recorded** (sftp and sync bytes are counted, not content).
>
> So work done over those paths leaves no session evidence — do not present Remote-SSH as the recommended developer path without saying so.
>
> The interactive SSH **shell** *is* recorded, when the run's recording is on and the server has a recording store, through the browser terminal's same masking pipeline, but an unregistered secret can remain in cleartext. There is **no delete-one route**. Recordings go by age-based retention (default: keep forever), or all of one person's at once by person erasure with the `recordings` scope ([Erasing a person in OPERATIONS.md](OPERATIONS.md#erasing-a-person)).

- An SSH **shell** session (`ssh <run-id>@host`, no subsystem/forward) is
  recorded exactly like the browser terminal: same tmux session, same masked
  live recorder (`internal/secretmask`), same asciicast pipeline. Nothing is
  recorded when the server has no recording store, when the run's recording
  is off ([`recording`](POLICIES.md#recording)), or for the harness sign-in
  run, which prints a credential.
- A recorded one appears in the run page's Recording tab. Its key starts with `ssh-`, where a browser attach uses a bare session UUID.
- `sftp`/`-L` traffic
  is binary protocol data, not terminal output, and is never recorded (masking
  and asciicast framing both assume text; recording binary transfer bytes
  would neither work nor mean anything).
- Masking scope: `internal/secretmask` masks values registered
  for the run, including credentials minted while a session is attached.
- An
  unregistered value a human **types** into the shell — pastes an API key,
  exports a token by hand — can appear verbatim in the recorded terminal output,
  subject to the retention window `WARDYN_RECORDING_RETENTION_DAYS` (default:
  forever).
- There is no route to delete or redact one recording in isolation
  once it exists; the only lever is the age-based retention sweep, which acts
  on all eligible recordings, not one.
- If a human types an unregistered secret
  into an SSH (or browser-attach) session, treat that recording as holding it in
  the clear until retention deletes it.
- What is masked: only the shell.
- SSH **exec**
  (`ssh <run-id>@host <command>`), **SFTP** and **direct-tcpip** (`-L`) are not
  masked: their bytes go from the sandbox to your client through no masking
  pipeline.
- So a registered secret a command prints reaches your terminal verbatim.
- The shell refuses to open, with an error line and an
  `authz.denied` row (`mask_state_unavailable`, target `ssh.shell`), when this
  server cannot prove the run's masking corpus complete:
  - a run dispatched before 0.8.6, after a restart, or a run whose person is being erased.
- A shell already
  open ends within about two seconds of that.

## Bounds

- **Keepalive.** The gateway sends each established connection a `keepalive@openssh.com` request every 30 seconds.
  - It closes the connection after 90 seconds (three intervals) with no progress from the client, or when one keepalive has gone unanswered for 5 minutes.
  - Progress is a keepalive answer, a global request from the client (its own keepalives among them), channel data read from the client, or a channel write that completed. Bytes that never complete a message count for nothing.
  - A write completes into window the client granted earlier and into kernel buffers. So a connection busy sending toward a slow link is not closed while the answer waits behind that data.
  - A dead peer is dropped within 90 to 120 seconds when nothing is being sent to it. While output is still queued toward it, such as a status line or `tail -f`, it is dropped after about 5 minutes. Either close frees its run's attach slot.
  - A failure reply counts as an answer; OpenSSH, PuTTY, paramiko and `wardyn sync` all give one.
  - A client suspended or asleep for more than 90 seconds can lose its session, where TCP alone would have kept it for minutes.
  - The same check re-reads each connection's key every 30 seconds whatever the traffic, so a deleted key or revoked session closes its connections too.
  - The close writes no audit row. wardynd logs `ssh gateway: closing a connection whose client stopped making progress`, with the reason, the run, the person and the time.
- **Connections.** At most 64 connections handshake at once (each within 15 seconds), at most 16 of them from one source address, and, counted apart, 256 authenticated ones stay open.
  - `WARDYN_SSH_MAX_HANDSHAKES` sets the handshake total, `WARDYN_SSH_MAX_HANDSHAKES_PER_SOURCE` the per-source bound and `WARDYN_SSH_MAX_CONNECTIONS` the authenticated one. Each authenticated connection holds memory and its channels' execs for its life, so raise `WARDYN_SSH_MAX_CONNECTIONS` only as far as the replica's memory allows. Behind a NAT, raise the per-source one.
  - Each handshake is a key exchange before any key is checked, so raising the total raises what an unauthenticated flood costs. A handshake total at or below the per-source bound lets one address hold every slot, and one at or below 8 lets refused connections hold them all for their 5 seconds.
  - Over a handshake bound a connection is closed before any byte; over the authenticated one, once it authenticates.
  - One person holds at most 8 authenticated connections, or all of `WARDYN_SSH_MAX_CONNECTIONS` without SSO, where every key is one person. `WARDYN_SSH_MAX_CONNECTIONS_PER_PRINCIPAL` sets it.
  - A connection over a person's share holds no established-connection slot and writes an `ssh.connection.reject` row. Its refusal work still counts against the handshake and per-source bounds: those slots are released when its handler returns, after that row is written. If the refusal pool admits it and it opens a channel within 5 seconds, it is told why.
  - The pool holds 8 such connections, one per person; any other is closed at once.
  - Every refusal counts in `wardyn_ssh_connections_refused_total{bound}` and logs a `connection refused at a cap` warning, at most once a minute.
- **Auth.** On the TCP port, registered public keys only — no password, no keyboard-interactive. With `WARDYN_SSH_TICKETS` on, `GET /api/v1/runs/{id}/ssh` accepts the `none` method only after a redeemed single-use ticket, and serves only the channel kinds the ticket's purpose names.
- `MaxAuthTries` is bounded per connection; an unknown key or a malformed
  username (anything that isn't a run id) is rejected and audited (`ssh.authenticate`,
  `outcome=failure`).
  - These unknown-actor refusals share the `auth.fail` rate bound (burst 5, 1/s), and a drop is counted in `wardyn_auth_failed_suppressed_total`.
  - A refusal that names a registered key's person is recorded at a per-key bounded rate (burst 5, 1/s).
  - Per-key buckets are capped at 1024 live keys; a key past the cap shares the `auth.fail` bound.
- **Owner-only, and the admin carve-out is a bounded-stale stamp, weaker than
  the web terminal's.**
  - SSH authorization is
    `run.created_by == the key's registered principal`, OR the run has no personal
    owner (`operator_owned`) AND the key's `role` column (migration `0043`) reads
    `admin` AND its `role_checked_at` (migration `0046`) is no older than
    `WARDYN_SSH_ROLE_TTL` (default `24h`).
  - A fresh admin key on a person's run is
    refused with reason `run_owner_only`, at connect and again at every new channel
    of an open connection.
  - The one exception is a support helper: a super admin's fresh, uncapped key enters a person's run while the run's owner has accepted their help request and ticked a terminal, commands, files or forward door.
    - Each channel kind needs its own door (shell, exec, sftp and sync, forward); an unticked kind is refused with its own sentence and an `ssh.channel.reject` row with reason `support_door_not_granted`.
    - The helper is governed as the owner is: `deny_interactive`, the channel switch and `data_out` all apply, and the admin exemption never does.
    - The connection is re-checked on every keepalive; a revoked, expired or unreadable grant refuses new channels and closes it.
    - The success row on `ssh.authenticate` carries `support_grant` and `entry` `support`.
  - A member's key never satisfies the override — only the
    owner check does, same as before.
  - Existing admin-stamped keys are not revoked:
    they keep working on the runs they own and on operator-owned ones.
  - The `role` column is stamped at `POST /me/ssh-keys` time, from the role the registering session actually held **then**.
  - It is also re-stamped, along with `role_checked_at`, on every OIDC login for that principal (`oidc.Config.OnLogin`, wired to `RefreshSSHKeyRoles` in [`cmd/wardynd/boot_deps.go`](../cmd/wardynd/boot_deps.go)):
    - a live read of the human's current role, applied to every key they hold, no re-registration required.
  - The gateway never
    consults the human's role live at connect time — SSH carries no session for
    `requireOperator` to read.
  - So the stamp is bounded-stale, not live, unlike
    the browser terminal's `requireOperator` gate, which reads the session's role
    fresh on every attach.
  - A demoted admin's already-registered key keeps its override only until whichever comes first:
    - their own next login (re-stamping `role=user`);
    - `role_checked_at` aging past `WARDYN_SSH_ROLE_TTL`, which applies even if they never log in again;
    - the key being deleted or registered again.
  - An operator who wants the override gone
    immediately can use `DELETE /people/{principal}/ssh-keys` as an admin or
    `security_admin`, or revoke the person's sessions to remove their tokens and
    keys together.
  - Owners can remove individual keys through
    `DELETE /me/ssh-keys/{fingerprint}`.
  - Existing channels still require teardown
    as described under [incident revocation](#revoking-access-during-an-incident).
  - Deleting a key and registering it again re-stamps it immediately, without waiting for a login or the TTL.
  - There is no in-place "update this key's role" endpoint.
- **The run's governance profile is a third door.** Even the owner is refused,
  with an `ssh.authenticate` failure naming the profile, when the profile the run
  was created under carries `deny_interactive`.
  - Only a super admin key is exempt, and a profile that cannot be read refuses too.
  - A limit set later reaches new
    connections and does not end ones already open (see "Limits that reach a running
    run" in [OPERATIONS.md](OPERATIONS.md)).
- **A key registered in the user view is capped, for good.** An admin whose
  console session is in the user view (member mode) can register a key; it is
  stored with `capped = true` (migration `0070_ssh_key_view_capped`) and role
  `user`.
  - A key registered with a CLI sign-in's access token is capped the same way.
  - A capped key never gains the admin override: the sign-in re-stamp
    (`RefreshSSHKeyRoles`) refreshes its `role_checked_at` but leaves its role
    `user`, the database refuses a capped row that reads `admin`.
  - The gateway refuses the override for a capped key before it reads the role.
  - The refusal is
    audited as `ssh.authenticate`, `outcome=failure`, reason "capped key (registered in the
    user view): no admin override".
  - The key still reaches its owner's own runs.
  - An
    uncapped admin key is registered outside the user view, from the Admin SSH keys
    card (Admin view → Settings, super admins only — [§1](#1-register-a-public-key));
    it reaches only runs with no personal owner.
  - The `ssh_key.add` audit row marks a
    capped key with `capped: true`.
- The **Admin override** badge: Settings (`/account`) badges a key **Admin override** from its stored `role`.
  - The badge does not show whether `role_checked_at` has aged past `WARDYN_SSH_ROLE_TTL`, so a badged key can still be refused once its stamp goes stale.
  - The audit log (`ssh.authenticate`, `outcome=failure`, reason "admin override stale") is the authoritative signal.
  - The view is self-service only. There is no console listing of another person's keys, for the same reason the API has none.
- An override connection is audited distinctly: the `ssh.authenticate` success event
  carries `override:true` in its data whenever the owner check did NOT match
  and the admin-role check is what let the connection through.
- So "who used
  the override, and when" is a normal audit-log query, not something you have
  to infer from `run.created_by` mismatches after the fact.
- Tracked as
  threat-model residual #15 in
  [../threatmodel/THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md), which
  documents the staleness ceiling above.
- **Pre-auth listener DoS bounds.** `ssh.NewServerConn` blocks with no default
  timeout, so an unauthenticated pre-auth connection is a real containment
  surface, not a nuisance:
  - a per-connection handshake deadline (cleared once auth succeeds — an
    established session is never killed by it);
  - bounded concurrent-connection counts, total and per source (a connection
    over either is closed before any handshake byte);
  - a small, documented cap on concurrent SSH channels — `session` (shell/
    exec/sftp) AND `direct-tcpip` (`-L` forwards) draw from the SAME per-run
    counter. So one run cannot exhaust the daemon's own resources by opening
    unbounded parallel shells OR unbounded forwards;
  - a separate bound on live terminal sessions: eight per run on each replica,
    web terminals and SSH shells together. A ninth is refused and audited as a
    `session.attach` failure.
- **Idle auto-stop.** A shell, a running `exec`, an open sftp subsystem, and a
  held `-L` forward ALL reset the run's idle clock when they open and every 30
  seconds while they are open.
  - A long `scp`, a slow `ssh run 'make build'`, or a
    tunnel held open in another terminal is exactly as protected as the
    interactive shell is.
  - So an attached run is not stopped by
    `auto_stop_after_sec`, on every channel kind, as long as those writes succeed
    (they are best effort, and a failed one is dropped).
  - A run nobody is attached
    to is idle like any other: with the shipped default policy a session's `-1`
    becomes the member ceiling of 3600.
  - So a run left detached for an hour is
    stopped (`run.autostop`).
  - That hour is the ceiling, not a lease.
  - To lengthen it,
    raise `auto_stop_after_sec` in the ceiling; a ceiling of `0` removes the cap but
    also turns idle stop off for every run that does not set its own.
  - Idle pause,
    the lease (`ends_at`) and `WARDYN_RUN_MAX_AGE` are separate clocks: see
    [Run lifetime](operations/run-lifetime.md#the-clocks-that-end-or-freeze-a-run).
- **Env allowlist.** A non-interactive `ssh <run-id>@host <cmd>` forwards only
  `TERM`/`LANG`/`LC_*` from the client's environment into the exec — nothing
  else the client's shell happens to export reaches the sandbox.
- **Audit actions**:
  - `ssh.authenticate` (every success; refusals are rate-bound),
    `session.attach` with `transport:ssh` in its data (the shell path, same
    action name the browser terminal uses, so a run's timeline shows
    both), `ssh.exec` (`argv`, `exit`), `ssh.forward` (`port`, `bytes`, `error`).
  - `ssh.sftp.transfer` (`bytes`, `bytes_in`, `bytes_out`, `error`), `ssh.sync.transfer` (`dir`, `direction` client-declared, `bytes_in`, `bytes_out`, `remove_requests` and `rename_requests` counted from the sftp framing (each file sent adds one rename), `laptop_deletes_reported` client-declared, `error`).
  - This is the source of record for these five;
    [`docs/AUDIT-ACTIONS.md`](AUDIT-ACTIONS.md) is the vocabulary reference for
    every other audit action in the system and points back here for these.

## Migration & internals

- Moved to [SSH gateway internals](operations/ssh-internals.md).
