# Desktop tier: a governed agent daemon on a managed laptop

- This is the deployment shape where Wardyn runs **on the developer's own machine** — one local daemon per laptop —
  - and the organization manages the *envelope* it runs inside (policy, agent images, audit destination) through the MDM it already uses to manage the laptop.
- It is a configuration, not a build. Every variable in [`deploy/desktop/wardyn.env.example`](../deploy/desktop/wardyn.env.example) already exists and is already documented in [ENV.md](ENV.md).
- Sibling shapes, for contrast: [the compose stack](../deploy/compose/README.md) (one host, demo/single-tenant) and [the Helm chart](../deploy/helm/wardyn/README.md) (a cluster, multi-user, SSO + RBAC, no shared docker socket).
- This tier sits below both.

## Tiers

| Tier | What runs on the laptop | Governed by | Named in the console and `wardyn setup status` as |
| --- | --- | --- | --- |
| Local only | A full `wardynd` with no org | The person at the keyboard | Local only — not governed by an organisation |
| Client-mode runner | `wardyn-runnerd`, no control plane and no console of its own; the owner claims it ([guide](operations/hybrid-laptops.md)) | The org | Nothing: the organisation's console shows "Organisation" |
| Enrolled daemon (deprecated) | A full `wardynd` enrolled with `WARDYN_ORG_URL` | The org | Enrolled with an organisation (legacy) |
| Org | The control plane itself, on a cluster or compose host | The org | Organisation |

- The desktop of a VM run, a window on your Mac and desktop sign-ins in a VM are in [macOS virtual machines](operations/macos-vms.md) and [Linux VM sandboxes](operations/linux-vm-sandboxes.md).
- Org enrolment of a full daemon (`WARDYN_ORG_URL`) is deprecated in 0.9 and removed in 1.0; use a client-mode runner. Design: [docs/design/0.9/PLAN.md](design/0.9/PLAN.md).

## Topology

![On a laptop runner, everyday work takes the normal path while each sandbox leaves only through its egress proxy, nothing connects in, and one outbound link brings runs from the organisation and carries audit back.](img/wardyn-laptop.webp)

- The figure says most keys are added at the proxy and not placed in the sandbox. An `ssh_key` never enters the sandbox. These do: `env_secret` and `file_secret` values; a `git_pat` token when the PAT broker is off (`WARDYN_GIT_PAT_BROKER=off`); and the AWS role credentials the sandbox's own AWS SDK makes from a `bedrock_sso` provider's sign-in. [Credentials](CREDENTIALS.md#every-kind-side-by-side) lists every kind.

The figure shows a client-mode runner, which runs no control plane: the organisation schedules its runs and writes its audit ([guide](operations/hybrid-laptops.md)). The deprecated enrolled-daemon shape runs its own `wardynd` and takes its envelope from MDM, which renders and re-asserts four files per device:

```
MDM ──▶ /etc/wardyn/wardyn.env        envelope
        /etc/wardyn/secret.env        secrets
        /etc/wardyn/policy.json       ceiling
        /etc/wardyn/site-config.json  proxy and providers

/etc/wardyn/age.key is minted by the installer, never from MDM.

wardynd ──▶ console at 127.0.0.1:PORT
   ├──▶ agent sandbox container
   └──▶ wardyn-proxy sidecar ──▶ egress
```

- `PORT` is 8080 unless `WARDYN_UP_PORT` says otherwise, resolved process environment (which includes `secret.env`) first, then `wardyn.env`, then 8080; the launcher probes the same port compose publishes.

Three properties define it:

- **A local daemon per laptop.**
  - No shared control plane, no cluster.
  - The daemon, its Postgres, its sandboxes and its proxy sidecars all live on the one machine.
  - Nothing about one developer's runs is visible to another.
- **An org-managed envelope, delivered by MDM.**
  - The four files above are rendered onto the device by the same management plane that already ships configuration profiles.
  - Wardyn does not know MDM exists; it reads an env file, a policy file and a site-config file, exactly as any other deployment does.
- **The developer is the operator.**
  - `WARDYN_LOCAL_MODE=true` means there is no SSO and no bearer token, and local-mode callers are *always* admins (`Server.requireOperator`'s own doc states this: "Admin-token and local-mode callers are ALWAYS admins").
  - One human, their own machine, admin on their own daemon.

## The ceiling

> [!IMPORTANT]
> **The developer is not the adversary in this tier.**

- **What the tier is for.**
  - The agent is the thing being governed.
  - An agent that runs unattended, reads a workspace, calls out to the network and edits code is a new and fairly wide surface on a machine that already holds credentials.
  - This tier gives the organization a real answer for that surface:
    - a policy ceiling the agent runs under by default, a pinned set of agent images, one egress route through `wardyn-proxy`, a recording of the session, and an audit trail that leaves the laptop.
- **What the tier is not.**
  - It is not a control against the person holding the laptop.
  - They are root on it.
  - They can edit `/etc/wardyn/wardyn.env`, replace `policy.json`, stop the daemon, or simply run the agent CLI directly with no Wardyn at all.
  - MDM re-asserts those files on its own schedule; it does not prevent an edit in between, and re-asserting a file cannot un-run a run.

> [!IMPORTANT]
> If your threat model *does* include the developer, this tier is the wrong one.

- The agent has to execute somewhere the developer does not administer, which is [the Kubernetes shape](../deploy/helm/wardyn/README.md),
  - where the runner talks to an API server under scoped RBAC and the human signs in as a user rather than an admin.

- See also [the threat model](../threatmodel/THREAT-MODEL.md) for what Wardyn as a whole does not defend against.

## Tamper posture

- There is one bypass worth naming explicitly, because it needs no root, no file edit and no MDM race — it is an ordinary, documented, supported API call.
- **A run may carry an `inline_policy`, and an admin's is not clamped.**
  - `Server.resolveRunPolicy` ([`internal/api/inline_policy.go`](../internal/api/inline_policy.go)) clamps a **member's** `inline_policy` to the operator's `DefaultPolicy` via `composer.Clamp`, so a member can never request wider egress, a lower confinement class or grant kinds the operator did not allow.
  - An **admin** is deliberately left unclamped — admins are the ceiling-setting authority, and that is correct on every other tier.
- On this tier the developer *is* that admin. So:

> [!IMPORTANT]
> `WARDYN_DEFAULT_POLICY` is the ceiling for the developer who does not go out of their way.
> It is not a ceiling for the developer who does.

- A run created with an `inline_policy` sets its own policy, through the normal console/API path, without touching a single MDM-managed file.

**What still holds when that happens:**

- **It is on the record.**
  - The unclamped inline spec is written to the audit feed as `policy.inline.apply`, followed by `run.create` ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)) — and `WARDYN_AUDIT_SINKS` fans both to the org SIEM, tagged with the device serial and the operator principal.
  - A developer who widens their own ceiling produces evidence that they did, on a machine they cannot retroactively edit the org's copy of.
- **Egress still goes through the proxy.**
  - The sandbox's only route off its per-run network is `wardyn-proxy`, whatever the policy says is allowed through it.
  - Widening the allowlist is visible in the decision log; there is no policy value that removes the sidecar.
- **The session is still recorded.**

> [!IMPORTANT]
> So the summary is: this tier converts "an agent is running loose on a corporate laptop" into "an agent is running inside a declared envelope, and every departure from that envelope is attributable."
> That is a governance control, not a containment boundary against the operator.

### Where those three claims stop being true

- Each bullet above has an edge.
- Read them before quoting the summary to an auditor.
- **"Produces evidence that they did" — unless the evidence is dropped or self-approved.**
  - The webhook sink is **at-most-once past a 4096-event buffer**: on a laptop that sleeps and flies, drops surface only on `/metrics` (nothing scrapes a laptop) and as a warning in the desktop log.
  - A disk spool that drains on recovery is the at-least-once upgrade and is **deferred**.
  - Separately, a member can **self-approve** their own `wait_for_review` egress request unless `WARDYN_EGRESS_SECOND_HUMAN` is set — and that check is **bypassed by the `admin-token` principal**, which on this tier is MDM-held automation.
  - It constrains humans in the console, not the management plane.
- **"Egress still goes through the proxy" — for the SANDBOX.**
  - When a run declares `ui_apps`, the relayed app's JavaScript executes in the *operator's own browser*, which Wardyn does not confine at all: that traffic is outside `wardyn-proxy` and outside any egress policy.
  - The relay is **off by default on this tier** (see the envelope) precisely so this is an opt-in, but it stops being true the moment it is enabled.
- **"The session is still recorded" — the SHELL is; exec and sftp are not.**
  - Turning on `WARDYN_SSH_LISTEN` makes both halves fleet-wide: `ssh` exec output and sftp payloads are **not** recorded and sftp uploads are not byte-counted, while the interactive SSH shell **is** recorded through the browser terminal's same masking pipeline.
  - Only registry-known secrets are masked: an unregistered secret pasted into the terminal can remain in cleartext.
  - There is **no delete-one route**. Recordings go by the age-based retention sweep (default: keep forever), or all of one person's at once by person erasure with the `recordings` scope ([OPERATIONS.md § Erasing a person](OPERATIONS.md#erasing-a-person)).
  - See [SSH recording and masking scope](SSH.md#recording).
  - A `wardynd` restart mid-run (an MDM upgrade window, a crash, a laptop waking) no longer loses the masking state. The secret values a run receives at dispatch are committed, sealed, before its sandbox starts, and any minted later before they are handed out; a restart reloads them.
    - An attach that cannot prove that state complete answers `503` `mask_state_unavailable`, and SSH refuses the shell; neither is streamed unmasked.
    - A run started before 0.8.6 has no such record, so after a restart it is refused at those doors until it ends.
    - See [Output masking, and the paths it does not cover](../threatmodel/THREAT-MODEL.md#41-output-masking-and-the-paths-it-does-not-cover).

Three more the tier inherits rather than introduces:

- the SSH gateway's admin override is a **bounded-stale 24h role stamp**, never a live check;
- whoever `POST`s a given SSH public key **first owns that fingerprint until that key is deleted**, and registering a key does not prove holding it;
  - recovery is operator-side — an admin or `security_admin`, which on m′ the developer explicitly is not. Once the rightful owner is verified out of band, they remove the registrant's keys with `DELETE /people/{principal}/ssh-keys` (see [Reclaiming a squatted fingerprint](SSH.md#reclaiming-a-squatted-fingerprint));
- and compose serves the console and the UI relay on a **shared origin**, a documented residual of this topology.

### Support sessions are not offered on this tier

- A run on a managed laptop's local daemon takes no support helper: a support request on a local-mode run is refused `409` `support_run_ineligible`, because the daemon has one seat.
- Its web apps, desktop and Files panel answer to the run's owner alone.

### Named gap: the browser lane is not available on this tier

- `wardyn run ssh` works on a managed laptop as of 0.7.
- The **browser** half of UI-in-container does not, and the envelope ships `WARDYN_UI_SANDBOX_LISTEN` commented out rather than pretending otherwise.
- The reason is wiring, not images.
- `agent-vscode` and `agent-novnc` are published with every release since 0.8.0 ([`release.yml`](../.github/workflows/release.yml)'s `images-ui-sandbox` job, #141), both `FROM` `agent-base`, never `agent-claude-code`.
- But the desktop envelope's `WARDYN_AGENT_IMAGES` does not register either by default — they are opt-in, not part of the installer's default catalog —
  - and a managed laptop has no repo and no build path: the launcher runs `--no-build` specifically so it "refuses to fall back to building from source on a laptop with no repo checkout".
- So enabling the listener here would still publish a port with nothing pinned to serve it, until an operator adds `agent-vscode`/`agent-novnc` to `WARDYN_AGENT_IMAGES` themselves.
- It works today on a **developer checkout** (`make agent-images` then `make test-e2e-ui-sandbox`).

## The member-mode profile (topology m′)

> [!NOTE]
> The developer's own page for this profile is [USERS.md](USERS.md); this section is the operator's.

- Everything above describes **topology a′: the developer is the operator**.
- It is the default; the person at the keyboard sets the policy that bounds them.
- Some deployments cannot accept that.
- If the box is org-managed *and* the developer must not be able to reconfigure their own sandbox governance, run the **member-mode profile**:
  - the same daemon, the same MDM envelope,
  - but the governance authority is **elsewhere** — an org IdP and MDM-managed config —
  - and the developer is a **member**.

**What changes.** The settings below, and one derived invariant:

| Setting | a′ (default) | m′ (member mode) |
|---|---|---|
| `WARDYN_LOCAL_MODE` | `true` — loopback callers are always admins | **`false`**, mandatory. Local mode bypasses public-API auth and would hand the developer admin outright |
| OIDC | absent | **required** — the org IdP authenticates the developer and `deriveRole` maps them to `user`. `WARDYN_OIDC_ROLE_MAP` / `WARDYN_OIDC_OPERATOR_EMAILS` are MDM-set, and the developer is on neither |
| `WARDYN_ADMIN_TOKEN` | not used | a **process credential** MDM injects and the developer does not read. It is never surfaced to the browser UI |
| `WARDYN_USER_DESKTOP` | unset | **`true`** — asserts the above rather than enforcing anything new |
| `WARDYN_ORG_URL` | not used | **optional.** Enrols this laptop; see [below](#wardyn_org_url). |

- The invariant the whole profile turns on is: **`isOperator(ctx)` is false for the developer's every request.**
- `WARDYN_USER_DESKTOP` adds no middleware — the admin/member split in `internal/api` already does the enforcement.
- It makes the assumption *checkable*, refusing to boot when local mode is on, OIDC is unconfigured, nothing separates admins from users (no `WARDYN_OIDC_ROLE_MAP`, `WARDYN_OIDC_OPERATOR_EMAILS` or stored role mapping, `WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST` or not), or `WARDYN_ADMIN_TOKEN` is the published demo token. Each would silently make the developer an admin again. It holds however the stack is started.
- Set `WARDYN_OIDC_ROLE_MAP` or `WARDYN_OIDC_OPERATOR_EMAILS`. With only stored role mappings, boot is refused earlier unless `WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST=true`.
- See `validateMemberModePosture` ([`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)).

**What the developer can still do.**

- Use the product: launch and kill runs, onboard workspaces they OWN, read what they own, author a *clamped* inline policy.
- `workspaces.owned_by` (migration `0048`) makes ownership real — CRUD, scan and build on their own workspaces, another member's answering the byte-identical 404 a missing one does.
- What they cannot do is anything that widens an egress ceiling, binds credential material, or writes the host: those `/workspaces` routes, policy CRUD and `PUT /site-config` all stay admin-only.

**Secrets are the one tier line 0.7 moved, and it moved TOWARDS the developer.**

- `PUT`/`DELETE /secrets/{name}` is self-service for any signed-in human and scoped to the caller's OWN namespace.
- `secretOwnerFromRequest` returns `""` for an operator and the caller's own principal for a member, so the developer writes their own row and can neither read, overwrite nor delete the operator's.
- Two things stay admin-only inside that: the operator's `""` namespace itself, and `?owner=<principal>` — reaching into another namespace
  - which answers `403 ?owner= is admin-only` to a member (and on a `PUT`, `403` to an admin too: a credential is set only by the person it belongs to).
- A run resolves its own owner's row and falls back to the operator's, never to another member's.
- The model-credential names — `anthropic-api-key`, `openai-api-key`, `bedrock-api-key` and the three AWS SigV4 names (`aws-access-key-id`, `aws-secret-access-key`, `aws-session-token`) — are refused for everyone, the operator included, with a `403 secret_name_reserved` that names Settings → Model providers.
- A member's model credential lives on a model provider, connected by that person for themselves (`PUT /api/v1/model-providers/{id}/credential`), never in a secret they name.
- See [who-gets-in.md § Multi-user](operations/who-gets-in.md#multi-user-who-can-change-what).

**Mounting their own project directory.**

- The one power m′ adds that no other tier has is a NON-operator naming a host bind source.
- It is bounded by operator/MDM-set env, never by anything the developer writes:

| Variable | What it bounds |
|---|---|
| `WARDYN_USER_WORKSPACE_ROOTS` | the absolute host directories a member's `local_dir` source may resolve into. **Unset = members may not mount host directories at all** (repos and operator-owned workspaces still work) |
| `WARDYN_USER_WORKSPACE_ROOTS_MAP` | per-member roots, JSON `{"<principal>": ["/abs/root"]}`. An entry **REPLACES** the shared list for that principal — per-member exists to narrow |
| `WARDYN_USER_WRITABLE_ROOTS` | where a member may mark their own mount writable. **Unset = every member mount is read-only** |
| `WARDYN_USER_WRITABLE_DENY` | carve-outs from the line above. **Deny wins**, and is checked first |

> [!WARNING]
> Use a dedicated projects directory. **Never `$HOME`, never `/`**: a root that wide leaves the credential-dotfile deny-list alone between a member and `~/.ssh`. Boot warns on `/` and the daemon's `$HOME`, not a person's, and starts anyway (a malformed root refuses boot).

- [ENV.md](ENV.md) carries the full semantics.

**Offboarding.**

- A departed member's owned workspaces point at an identity nobody can sign in as.
- `POST /workspaces/{id}/reassign` (admin-only, idempotent) returns each to the operator and audits `workspace.reassign` naming the `from_owner`.

### `WARDYN_ORG_URL`

- **optional.**
- **Deprecated in 0.9 (removed in 1.0): boot logs a warning. Use a client-mode runner ([guide](operations/hybrid-laptops.md)).**
- Set it to enrol this laptop into a remote org control plane — see [Enrolling into an org control plane](#enrolling-into-an-org-control-plane) below.
- Unset (the default) is m′ with no hybrid posture at all: the laptop still keeps its own runs and its own audit table, forwarding nothing upward.

### Enrolling into an org control plane

- This is the first phase of hybrid (issue #103): the laptop keeps its full `wardynd` in member mode and gains exactly two things — a device credential and an upward audit forwarder.
- It does not change where runs execute. Each run's runner pool decides that: see [Runner pools](operations/runner-pools.md).
- A member-mode laptop cannot set `WARDYN_SSO_ONLY`: member mode needs the admin token as a process credential (`validateSSOOnlyPosture`, [`cmd/wardynd/boot_posture.go`](../cmd/wardynd/boot_posture.go)). It can still enrol into an SSO-only org: `handleDeviceEnrol` ([`internal/api/devices_auth.go`](../internal/api/devices_auth.go)) redeems a single-use admin-minted token, and the `wdd_` bearer reaches only `/api/v1/devices/{id}/*`, never the console. A client-mode runner registers with a single-use `wdr_` token, not a console sign-in.

**Enrolling.**

- Hybrid enrolment is done by `wardynd` at boot, not by `install.sh`: the installer's first-device enrolment (minting `age.key`, below) is a separate, earlier step.
- An org admin mints a single-use token (`POST /api/v1/admin/devices/enrolment-tokens`, valid for 72 hours) and MDM renders it into the laptop's `secret.env` as `WARDYN_ORG_ENROLMENT_TOKEN`, and sets `WARDYN_ORG_URL` alongside `WARDYN_USER_DESKTOP=true` (`wardynd` refuses `WARDYN_ORG_URL` without member mode).
- At boot, with no device credential stored yet, `wardynd` posts the token to `WARDYN_ORG_URL` and stores the device credential the organisation returns in the laptop's age-encrypted secret store under the reserved name `wardyn-org-device-credential`
  - the same store `age.key` protects, never an MDM-delivered file.
- No credential and no token, or an enrolment call that fails (the organisation unreachable included), **refuses the boot**.
- The service manager and the 300s converge tick retry it.
- A retry helps only while the token is unspent and unexpired.
- The organisation spends a token when it accepts it.
- So an enrolment whose answer never reached the laptop, or that failed on the organisation's side after that, leaves every later retry refused `401` until an admin mints a new token.
- See `bootHybrid` ([`cmd/wardynd/boot_hybrid.go`](../cmd/wardynd/boot_hybrid.go)).
- The stored credential is bound to `WARDYN_ORG_URL`; changing the URL needs a fresh enrolment token, or the boot refuses.

**Forwarding.**

- Once enrolled, `wardynd` pushes this laptop's own audit rows to the organisation's table, 500 at a time, on a 15s tick, from a durable cursor — **at-least-once**:
  - the cursor advances only after the organisation acknowledges a batch,
  - and a re-sent batch is recognised by its row hash rather than double-recorded.
- That is the opposite failure mode from the `WARDYN_AUDIT_SINKS` SIEM webhook above, which is **at-most-once** past its 4096-event buffer.
- The org path is built to never lose a row, at the cost of buffering rather than dropping when the organisation is unreachable.
- See `Forwarder.step` ([`internal/federation/forwarder.go`](../internal/federation/forwarder.go)).

**Revocation.**

- An admin or security admin revokes a device (`DELETE /api/v1/admin/devices/{id}`); its next push or heartbeat is answered 401, which the forwarder records as a durable local mark.
- A restart, the organisation reachable or not, comes back still revoked.
- From that point every run-creating path on this laptop (`POST /runs`, harness login, record runs, source scans, site-config probes) answers `503`, naming re-enrolment, through the one gate `Server.createRun` ([`internal/api/org_revocation.go`](../internal/api/org_revocation.go)).
- A run created in the gap between the revocation and the forwarder's next call — at most one 15s tick, longer while the organisation was unreachable — is legitimately local.
- Only re-enrolling with a fresh `WARDYN_ORG_ENROLMENT_TOKEN` clears the mark.

**The ceiling, restated for m′.**

- Member mode narrows the API surface the developer reaches; it does not change who owns the laptop.
- They are still root on it: they can edit `/etc/wardyn/wardyn.env` and restart the daemon in local mode, at which point they are the operator again.
- MDM re-asserts the file on its own schedule and the change is on the record, but nothing prevents the window.
- So m′ buys **a governance boundary that holds for a developer who does not go out of their way, and an audit trail for one who does**
  - the same shape of promise as a′, drawn one tier tighter.
- If your threat model genuinely includes the developer, the agent has to execute somewhere they do not administer; that is [the Kubernetes shape](../deploy/helm/wardyn/README.md), not this one.
- Residuals #25–#27 in [the threat model](../threatmodel/THREAT-MODEL.md) state the member-mount and admin-access limits verbatim.
- Member mode does not require `WARDYN_AUDIT_SINKS`. Without it, no audit row goes to a SIEM. An enrolled laptop still forwards its rows to the organisation; an unenrolled one keeps them only in its own audit table, which `down --purge` destroys. Set it in `secret.env` when the evidence must reach a SIEM.

## The MDM file table

| File | Owner | Mode | Contents | Why |
|---|---|---|---|---|
| `/etc/wardyn/wardyn.env` | **MDM** | `0644` | the non-secret envelope — `WARDYN_LOCAL_MODE`, `WARDYN_LOCAL_OPERATOR`, `WARDYN_DEFAULT_POLICY`, `WARDYN_AGENT_IMAGES`, `WARDYN_LISTEN`, `WARDYN_RUNNER`, `WARDYN_WORKSPACES_ROOT`, `WARDYN_TRUSTED_CA_FILE` | fleet-uniform, non-sensitive; readable is fine and makes support tractable — a CA cert is public, unlike the age key below |
| `/etc/wardyn/secret.env` | **MDM** | `0600` | secret-bearing variables, in shell syntax (the launcher sources it, so single-quote a JSON or spaced value) — `WARDYN_AUDIT_SINKS` (its JSON carries the SIEM `bearer_token`), and `WARDYN_ADMIN_TOKEN` and `WARDYN_OIDC_CLIENT_SECRET` on the SSO variant | these are org credentials, uniform across the fleet, so MDM is the right delivery path — but they are not per-device secrets and `0600` does not make them ones |
| `/etc/wardyn/policy.json` | **MDM** | `0644` | the default `RunPolicySpec` — confinement class, allowed egress, eligible grant kinds ([POLICIES.md](POLICIES.md)) | this file *is* the managed ceiling; it is the reason the tier is called managed |
| `/etc/wardyn/site-config.json` | **MDM** | `0644` | corporate network facts and provider policy; see [below](#etcwardynsite-configjson). | environment-shaped, identical across the fleet, and re-applied after a reset |
| `/etc/wardyn/age.key` | **the installer, on the device** | `0600` | the age identity backing this laptop's secret store (`WARDYN_AGE_KEY`) | **never via MDM** — see below |

- The launcher runs as root and refuses to start while `wardyn.env`, `secret.env`, `policy.json` or `site-config.json` is not owned by root or is group- or world-writable.
- It names the file and its mode; ship the file root-owned at the mode above and re-run.
- On the member-mode profile (`WARDYN_USER_DESKTOP`), and with sign-in configured (`WARDYN_OIDC_ISSUER`), the launcher also refuses to start until MDM has delivered `secret.env`. The value it checks is `WARDYN_ADMIN_TOKEN`, from the environment `secret.env` sets, else from `wardyn.env`: at least 32 bytes and not the published demo token. `down` still stops the stack.
  - Put the token in `secret.env`. The launcher also accepts it from `wardyn.env`, which is mode `0644`, so a token there is readable by every local account, the developer included, and the launcher does not warn.

### `/etc/wardyn/site-config.json`

- corporate network facts — upstream proxy, artifact mirrors, SCM hosts —
- and, since 0.7.2, the org's **provider policy**: `workspace_providers` and `agent_providers` (`wardyn site-config set`; see the note below this table) —
- and, since 0.8.4, `branding.logo_path`, a logo file under `/etc/wardyn` ([Console branding](operations/console-branding.md)).

**The two provider blocks, and why an old MDM file cannot delete them.**

- `workspace_providers` says which git hosts and org paths a run may clone from, which credential lanes it may use there, and the ephemeral/drive storage ceilings.
- `agent_providers` says which agents this org offers and how each reaches its model.
- `wardyn site-config set` is a **full-document replace**, but a key the file does not NAME is **carried forward, not cleared**.
- The CLI strict-decodes and re-marshals, so an omitted (or `null`) block leaves the stored one alone.
- `set` prints which post-0.6.6 keys it left as the server already had them.
- That carry-forward is what stops the 5-minute converge on a laptop whose MDM file predates 0.7.2 from silently deleting the org's provider policy on every tick.
- To CLEAR a block deliberately, write it as `{}` — the only clear form that behaves the same on this door and on the API.

### An org `default_disk_mib` runs UNCAPPED here, with a warning

- The `storage.ephemeral` ceilings in `site-config.json` are the one part of the provider policy that lands differently on this tier, and it is deliberate.
- A `default_disk_mib` is a size Wardyn **fills in** for a run that requested none; `disk_mib` on a policy is a size the policy **wrote**.
- On Docker, a writable-layer cap needs `overlay2` on an `xfs` filesystem mounted with `pquota` — and the desktop default everywhere that matters (Docker Desktop, WSL2, stock Ubuntu/Debian) is overlay2 over ext4, which cannot take one.
- There, a policy-authored `disk_mib` is **refused** (`main_drive_unenforceable`), because a promised cap must not silently evaporate.
- A requested or default size instead **runs uncapped with a warning** — a `slog.Warn` carrying `enforcement: none`, the same word the admin setup status reports for this host's disk cap.
- The bit that tells the two cases apart is on the run's own record: `run.policy.resolve` carries `disk_mib_filled` and `disk_mib_basis`, so a reader can see whether the number came from the request, a default or the policy.
- It never fails closed, and that is the whole reason for the split:
  - an org default reaches laptops through this file,
  - so failing closed on it would stop every request-less run on every desktop in the estate the day an admin typed a number into the Storage tab.
- A fleet that genuinely needs the cap needs an xfs+pquota backing filesystem, or the Kubernetes tier, where the same number is an `ephemeral-storage` limit the kubelet enforces by eviction ([OPERATIONS.md](OPERATIONS.md)'s "Kubernetes: known gaps").
- The three-way Docker split is in [POLICIES.md](POLICIES.md)'s `disk_mib` row.

### Why `age.key` never rides in an MDM payload

- `WARDYN_AGE_KEY` decrypts the secret store on the device.
- Minting it once, locally, with `wardynd -gen-age-key` and writing it `0600` gives every laptop a key that exists in exactly one place.
- Pushing it from MDM instead would give the management plane one key that opens every laptop it was pushed to —
  - and it would sit in an MDM payload database, a config-profile export and a backup, all of which have a wider audience than the device does.
- The failure mode of the per-device key is that losing a laptop loses that laptop's stored secrets.
- That is the intended cost, not a gap to design around.
- What to back up on a device, and what a restore does not bring back, is in [Recovery set by deployment](OPERATIONS.md#recovery-set-by-deployment).
- A note on the mechanism: wardynd reads the key as a **value** in `WARDYN_AGE_KEY`, not as a path — there is no `WARDYN_AGE_KEY_FILE`.
- So the installer writes `/etc/wardyn/age.key` and whatever launches wardynd reads that file into the variable.
- Leaving the variable unset is not a safe default: the daemon then generates an **ephemeral** key per boot and fails closed on anything persisted under the previous one.

### Posture switches are env vars, never site-config

- Anything that changes the *security posture* of this deployment belongs in `wardyn.env`, not in `site-config.json`.
- `PUT /site-config` keeps most blocks a write leaves out ([OPERATIONS.md](OPERATIONS.md#network-upstream-proxy-and-egress-redirects)), but every other key is replaced, so a partial write can still drop a setting.
- Keep it to corporate network facts — proxy, mirrors, SCM hosts — and the org's provider policy.
- Keep posture in the env file, where a missing line is a missing line and not a reverted setting.

**Why the provider policy is the exception, and what makes it a safe one.**

- `workspace_providers` and `agent_providers` are *org policy*, not process posture, and this file is the only channel MDM already delivers to every laptop.
- Routing them through `wardyn.env` would mean a new MDM payload for a document that changes as often as the org's forge list does.
- They are safe on the full-document-replace door for one specific reason: both keys are **carried forward when the file does not name them** (the MDM-row note above).
- So they are the two keys a partial write does not drop.
- That protection is the carry-forward, not the replace semantics.
- Every other key in this document still behaves the way the paragraph above describes.
- A `wardyn.env` variable is still the answer for anything that decides what this daemon *is* rather than what the org *allows*.

**On `a′`, MDM overwrites what the developer changed in the console.**

- The developer is the admin on this tier, so they can edit the provider policy at `/admin/providers` —
  - and `wardyn-desktop.sh` re-applies `/etc/wardyn/site-config.json` on **every converge tick** (every 5 minutes; reapplying the file replaces the settings it manages without appending duplicate entries).
  - Each successful save is audited as a `site_config.write` event and may replace local console edits.
- If the MDM file NAMES `workspace_providers` or `agent_providers`, the org's copy wins within five minutes and the console edit is gone with no warning.
- The file is the authority, which is the point of the tier.
- If the MDM file omits those keys, the carry-forward leaves the local edit standing indefinitely.
- Both outcomes are correct; which one an org gets is decided by what its MDM payload contains, so decide that deliberately rather than discovering it from a support ticket.
- On `m′` the question does not arise: `PUT /site-config` and the provider endpoints are admin-only and the developer is a member.

## The install lane

Five files, all under [`deploy/desktop/`](../deploy/desktop/):

| File | Role |
|---|---|
| [`install.sh`](../deploy/desktop/install.sh) | Run once, as root; see [below](#installsh). |
| `com.wardyn.daemon.plist` | The launchd `LaunchDaemon`; see [below](#comwardyndaemonplist). |
| [`wardyn.service`](../deploy/desktop/wardyn.service) + [`wardyn.timer`](../deploy/desktop/wardyn.timer) | The systemd analogue; see [below](#wardynservice--wardyntimer). |
| [`wardyn-desktop.sh`](../deploy/desktop/wardyn-desktop.sh) | What the plist actually runs; see [below](#wardyn-desktopsh). |

### `install.sh`

- Run once per device, as root (an MDM package's postinstall step, or by hand on a test machine).
- Creates `/etc/wardyn`, mints `age.key` if one doesn't already exist (`wardynd -gen-age-key`, `0600`, never overwritten — see [What the enrolment mint pulls](#what-the-enrolment-mint-pulls), because that one command runs a container image as root).
- Registers the platform's converge job — [`com.wardyn.daemon.plist`](../deploy/desktop/com.wardyn.daemon.plist) with launchd on macOS, `wardyn.service` + `wardyn.timer` with systemd on Linux — pointed at `wardyn-desktop.sh` wherever the installer bundle sits on disk.
- With no Docker daemon or image it exits 1 as incomplete, but registers the converge job, which mints `age.key` once Docker and `wardyn.env` are there. Until then a `.deb` stays unconfigured (`dpkg --configure -a`) and an `.rpm` reports a failed scriptlet.
- `--uninstall` reverses it (keeping `age.key` and the database); `--uninstall --purge` destroys both.
  - If neither the launcher nor `docker compose -p wardyn-desktop down` can stop the stack, `--uninstall` exits 1 and names the command to run once Docker answers.

### `com.wardyn.daemon.plist`

- The launchd `LaunchDaemon`.
- Runs `wardyn-desktop.sh up` at load and every 5 minutes after (`StartInterval`) — the same "re-assert, don't assume" posture MDM uses for the files it owns, not a foreground process launchd has to keep alive.
- `wardynd`'s own container carries `restart: unless-stopped`; this job's only work is making sure the *stack* is up.

### `wardyn.service` + `wardyn.timer`

- The systemd analogue.
- `Type=oneshot` driven by the timer — `wardyn-desktop.sh up` converges and exits, exactly as the launchd job does, so a `Restart=` would fight the timer.
- `OnBootSec` mirrors `RunAtLoad` and `OnUnitActiveSec=300s` mirrors `StartInterval`; the two platforms must not drift, and [`scripts/test-desktop-profile.sh`](../scripts/test-desktop-profile.sh) asserts they do not.
- Logs to journald rather than a file, which is where a Linux operator looks and which rotates on its own.

### `wardyn-desktop.sh`

What the plist actually runs. In order, it:

1. Reads the envelope out of `/etc/wardyn`.
2. Brings up [`deploy/desktop/docker-compose.yaml`](../deploy/desktop/docker-compose.yaml), which `include:`s the same [compose stack](../deploy/compose/README.md) every other single-host deployment uses, and exports `WARDYN_MANAGED_DIR=/etc/wardyn` so that stack's own read-only mount gives `WARDYN_DEFAULT_POLICY` sight of the managed policy file.
3. Waits for `/healthz` on the published port.
   - The port is `WARDYN_UP_PORT`: process environment including `secret.env`, then `wardyn.env`, then 8080.
   - A value that is not a whole number from 1 to 65535 stops the launcher with a message naming the key.
4. Idempotently applies `site-config.json` if MDM has delivered one.

### What the enrolment mint pulls

- `wardynd -gen-age-key` is a container command, so minting this device's secret-store identity means `install.sh` runs a `wardynd` image **as root**, once, before MDM has delivered anything.
- Which image:

| | |
|---|---|
| Default | `ghcr.io/cjohnstoniv/wardynd:latest` |
| What that tag is | the **continuous, main-tip** half; see [below](#what-that-tag-is). |
| Verification | none. Nothing in this lane verifies that signature or a digest, and no repo gate covers it: [`scripts/check-image-pins.sh`](../scripts/check-image-pins.sh) reads Dockerfile `FROM`s and `deploy/compose/*.yaml`, so a `docker run` in a shell script is outside it by construction. |
| Override | `WARDYN_INSTALL_IMAGE` (also in [ENV.md](ENV.md)) — `sudo WARDYN_INSTALL_IMAGE=ghcr.io/cjohnstoniv/wardynd@sha256:<digest> ./install.sh` |

- **A fleet should pin it**, to the same digest `wardyn.env` already pins for `WARDYN_WARDYND_IMAGE` (or a corporate mirror of it).
- The stack the device then *runs* is pinned by digest either way.
- `wardyn.env.example` says so in its own comment, and `wardyn-desktop.sh` reads the pin out of the envelope.
- So the mutable tag is confined to this one enrolment call.
- That is still a container running as root on the device,
  - with the master key for its secret store as the output,
  - which is why `install.sh` prints a warning when the ref it is about to run carries no `@sha256:`.
- Both platforms ship.
- `install.sh` branches on `uname -s`: the macOS path is unchanged, and the Linux path installs the systemd unit + timer.
- They are genuinely different files rather than one portable script because the divergence is not cosmetic — `chown root:wheel` is a **hard failure** on Debian and Ubuntu, which have no `wheel` group, under `set -euo pipefail`.
- **Two shapes the bundle arrives in.**
  - Run in place from a checkout (a trial install), `install.sh` registers the converge job at that checkout's path.
  - For a fleet, [`scripts/build-desktop-package.sh`](../scripts/build-desktop-package.sh) builds a `.deb`/tarball (`--rpm` adds a `.rpm`, built inside a Fedora container — it costs a docker pull, so it is opt-in, not the default) from a **clean git tree**
    - never the working directory,
    - because `deploy/compose/.env` on a maintainer's box carries a live `WARDYN_AGE_KEY` and packaging it would make every device's secret store decryptable by anyone holding the package.
  - Without `dpkg-deb` there is no `.deb`; `--rpm` still builds the `.rpm` or fails.
  - The payload lands at `/usr/local/lib/wardyn/deploy/desktop/` (with [`scripts/lib/common.sh`](../scripts/lib/common.sh) beside it at `/usr/local/lib/wardyn/scripts/lib/`, which is why the `deploy/` level in that path is load-bearing), and the CLI at `/usr/local/bin/wardyn`.
  - Both shapes run the same `install.sh`; only the path it registers differs.
- **Enrolment runs one container image, as root.**
  - `install.sh` mints `age.key` by running `wardynd -gen-age-key`, and the image it pulls for that defaults to `ghcr.io/cjohnstoniv/wardynd:latest` — the CONTINUOUS, main-tip tag.
  - [`.github/workflows/publish-image.yml`](../.github/workflows/publish-image.yml) moves it after CI passes on `main`.
  - It pushes `:sha-<short>` first, checks that the image reports its commit, signs that digest, and only then points `:latest` at it.
  - Nothing in this lane verifies that signature, and the tag is not the digest the envelope then pins.
  - That is the one place on this page where a tag does move under the fleet, and it is bounded to first-device enrolment.
  - A fleet that will not accept it resolves a digest, verifies **that digest** with the `publish-image.yml` identity ([VERIFY.md](VERIFY.md#the-continuous-lane)), and passes it via **`WARDYN_INSTALL_IMAGE`** ([ENV.md](ENV.md))
  - or sets it to the release digest already pinned in `wardyn.env`, or to a corporate mirror of it:

```sh
sudo WARDYN_INSTALL_IMAGE=ghcr.io/cjohnstoniv/wardynd@sha256:<digest> ./install.sh
```

- Everything the plist and the wrapper do is exercised, machine-verifiable and daemon-free:
  - [`scripts/test-desktop-profile.sh`](../scripts/test-desktop-profile.sh) (wired into `make test-scripts`) checks the envelope parses, every variable it sets is a real documented one,
  - the policy path and the compose mount agree,
  - the plist is valid XML,
  - and — where `systemd-analyze` is present — the rendered systemd units verify.
- [`.github/workflows/ci.yml`](../.github/workflows/ci.yml)'s `helm-install-test` job (its desktop-envelope half) goes further and actually boots the compose profile with this commit's example envelope, then proves the three things this document claims:
  - `/policies/default` really does serve the managed file,
  - a run naming no policy really does resolve to that ceiling,
  - and a synthesized profile really is clamped to it (see "Tamper posture" above for what "clamped" does and does not mean once the caller is an admin).

#### What that tag is

- the **continuous, main-tip** half of image publishing —
- [`publish-image.yml`](../.github/workflows/publish-image.yml) pushes it after CI passes on a push to `main`, so it lags `main` by one CI run, and signs it by digest (keyless) after pushing it.
- The signature identity is in [VERIFY.md](VERIFY.md#the-continuous-lane).
- `:latest` can move, this lane has no SBOM or provenance, and it is not a release.

## Model access on m′

- Model access on m′ is a model provider's, like everywhere else:
  - an admin adds the providers (Settings → Model providers, admin-only),
  - and each member connects their OWN credential for one — a key, a Claude sign-in or an AWS sign-in — which lands in their own namespace and serves only their own runs.
- See [USERS.md § Your model connections](USERS.md#your-model-connections).
- m′ makes **OIDC mandatory**, so every credential has a person it belongs to.
- Bedrock is a provider like any other (`bedrock_sso` or `bedrock_bearer`); its region, model and base URL live on the provider record an admin writes, not in the daemon's environment.
- The credential is never resident for a bearer: the proxy TLS-MITMs `bedrock-runtime` and injects it, and the sandbox holds only a placeholder.
- A `bedrock_sso` run holds that person's own short-lived role credentials ([`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) §5.1a).

## Operational hygiene

**Log rotation.**

- The LaunchDaemon appends stdout *and* stderr to one `/var/log/wardyn/desktop.log` every 300s forever, and compose sets no `max-size` — nothing bounded it.
- `install.sh` now lays down `/etc/newsyslog.d/wardyn.conf` (macOS).
- Linux logs to journald, which rotates itself; the shipped `logrotate` fragment is only for an operator who has redirected the converge job's output to a file.
- It keeps **seven generations, not one**, deliberately: the audit-drop counter above surfaces *only* as a warning in this file, because nothing scrapes `/metrics` on a laptop.
- Rotating aggressively would destroy the evidence that the SIEM fanout dropped events — on the tier that sells recorded evidence.

**Fleet posture.**

- There is no posture endpoint and none is needed: `wardyn support-bundle` already collects it.
- Schedule it from MDM and collect the file:

```sh
# MDM-scheduled, e.g. daily. The admin token is MDM-held; the developer never
# reads it, and on m′ they could not use it anyway.
wardyn support-bundle --output "/var/log/wardyn/support-$(date +%F).tar.gz"
```

**Leaked sandboxes.**

- A run row that is terminal but still carries a sandbox ref can leave that sandbox running.
- The **boot** reconciler already tears this down (its label-keyed sweep plus the store-state verdict).
- So what was missing was not another boot pass but an **on-demand** one.
- For the shape a laptop actually produces: suspend for a week, wake with dead sandboxes, never reboot, so no boot pass ever runs:

```sh
curl -fsS -X POST -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN" \
  http://127.0.0.1:8080/api/v1/admin/sandboxes/sweep
```

- **Decision, recorded:** the on-demand route, **not a ticker, and not a second boot pass**.
  - A ticker was rejected on cost — the sweep calls `ListRuns` unpaged and probes every terminal run carrying a ref, so it grows with run history forever and would additionally need leader election.
  - A second boot pass was rejected on evidence: wiring it there makes the existing reconciler tear the same sandbox down **twice**, which its own test asserts against.
  - MDM can schedule the route like the support bundle.

> [!IMPORTANT]
> - **A restart mid-run refuses output it cannot mask; it does not record it in cleartext.**
> - The secret values a run receives at dispatch are committed, sealed, before its sandbox starts, and any minted later before they are handed out. A `wardynd` restart (an MDM upgrade window, a crash, a laptop waking) reloads them.
> - For a run whose masking state cannot be proved complete, a recording upload or attach answers `503` `mask_state_unavailable`, and SSH refuses the shell.
> - This tier restarts often: a 300s converge timer, an upgrade model that is a daemon restart, and a machine that sleeps.
> - So expect that refusal, and a gap in the recording, for a run started before 0.8.6 or while Postgres is unreachable.
> - See [Output masking, and the paths it does not cover](../threatmodel/THREAT-MODEL.md#41-output-masking-and-the-paths-it-does-not-cover) for the paths that were never masked.

## The laptop is sometimes offline

- A managed laptop lives in airplanes and coffee shops.
- These reach the network, or depend on it; here is what each does when it cannot.

| Site | Offline behaviour |
|---|---|
| The converge job's image pull | **Fine.** It runs `--pull missing`, so an image already on the box is used as-is. (It used to be `--pull always` under `set -euo pipefail`, which killed the launcher and left the stack **down even though every image was local**.) |
| OIDC discovery at boot (m′ only) | Fails boot on first enrolment; afterwards starts with sign-in closed and retries. See below. |
| First-device enrolment (`install.sh`) | **Needs the network, once.** It mints `age.key` by running `wardynd -gen-age-key`, so it needs that image — `ghcr.io/cjohnstoniv/wardynd:latest` unless `WARDYN_INSTALL_IMAGE` names another (see "The install lane"). This is inherent: enrolment cannot complete offline. Pre-seed that exact ref, or enrol on-network. |
| Audit fanout to the SIEM | **Drops past the buffer.** At-most-once beyond 4096 events; see the ceiling above. This is the one that loses evidence rather than recovering. |
| Hybrid enrolment to the org control plane (m′ only, `WARDYN_ORG_URL` set) | **Needs the network, once.** See [below](#hybrid-enrolment-to-the-org-control-plane). |
| Audit forwarding to the org control plane, once enrolled | **Buffered, not dropped.** Rows accrue past the durable local cursor and `/healthz`'s `org_federation.lag` (and `wardyn_org_federation_lag`) grows; nothing is lost, because the org path is at-least-once, unlike the SIEM row above. The backlog drains once the organisation is reachable again. |
| Runs, once the organisation has revoked this device | **Fails closed, deliberately.** See [below](#runs-once-the-organisation-has-revoked-this-device). |

**Why the IdP case is not a bug.**

- On m′, OIDC is the only authentication, so a daemon must never serve authenticated routes with nothing behind them.
- On the first boot with an issuer, `wardynd` therefore fails boot rather than degrading, inside a 30s budget: a daemon that never finishes booting cannot serve anything.
- Once it has booted with that issuer, a provider that does not answer no longer stops boot. `wardynd` starts with sign-in closed (no new sign-in without the provider) and retries in the background; people already signed in keep their sessions.
- It is not stranded: `wardynd`'s container carries `restart: unless-stopped`, and the converge job re-asserts every 300s.
- It recovers on its own when the network returns.
- What was missing was not retry but **diagnosability**: the launcher said only *"wardynd did not become healthy"*.
- It now prints the daemon's last lines and names this cause first.

**Three different "offline"s, because they fail differently.**

- A blackholed host fails fast; an *unreachable* IdP is the quick case.
- A **captive portal** is the slow one: DNS resolves and the connection hangs, so each attempt spends the whole 30s budget.
- A laptop with no link at all still has loopback and the Docker bridge, so the stack itself comes up — only the outward-facing dependencies fail.
- When testing this, use the mode that matches the site: reachable-but-hanging is the one that exercises the boot budget.

### Hybrid enrolment to the org control plane

- **Needs the network, once** — a separate step from the `install.sh` row above: `wardynd` does it at boot, reaching the organisation rather than an image registry.
- A boot with no stored device credential and no reachable organisation refuses, naming the missing token or the failure;
- the service manager retries, which helps only while the token is unspent and inside its 72 hours —
- a spent or expired token needs an admin to mint a new one.
- Enrol on-network.

### Runs, once the organisation has revoked this device

- **Fails closed, deliberately.**
- Every run-creating path answers `503` naming re-enrolment, the organisation reachable or not —
- a run substituting local execution for an org-refused device would be the placement-substitution mistake this tier does not make.
- See [Enrolling into an org control plane](#enrolling-into-an-org-control-plane).

## Which Docker socket

> [!IMPORTANT]
> **This is the tier's likeliest install failure, and it is invisible in CI.**

- The converge job runs as **root** — a LaunchDaemon on macOS, a system systemd unit on Linux — because it reads `/etc/wardyn/age.key` at `0600`.
- But Docker Desktop, Colima, rootless Docker and Podman all expose a **per-user** socket.
- Auto-detection shells `docker context inspect`, which as root reads *root's* contexts, not the enrolled user's.
- CI's daemon is root-reachable, so the question never arises there.

| Runtime | Root-reachable? | Set `WARDYN_DOCKER_SOCK`? |
|---|---|---|
| Docker Engine (Linux, default) | yes (`/var/run/docker.sock`) | no |
| Docker Desktop (macOS, default socket) | yes | no |
| Colima | **no** — `~/.colima/<profile>/docker.sock` | yes, absolute path |
| Rootless Docker (Linux) | **no** — `/run/user/<uid>/docker.sock` | yes, absolute path |
| Rootless Podman (Linux) | **no** — `/run/user/<uid>/podman/podman.sock` (`$XDG_RUNTIME_DIR/podman/podman.sock`, the default `podman-system-service` binds — the same one [`scripts/test-podman.sh`](../scripts/test-podman.sh) defaults to) | yes, absolute path |

- `wardyn-desktop.sh` reads `WARDYN_DOCKER_SOCK` **from the envelope** — so MDM carries it to every device — and it takes precedence over auto-detection.
- If nothing resolves, it **refuses to start and prints what it tried**, rather than converging against the wrong daemon or hanging.
- That refusal is deliberate: a converge that "succeeds" against a daemon the developer never uses is worse than one that fails.

**Enrolment has the same problem and a different override.**

- `install.sh` also runs as root, and it also needs the daemon — it mints `age.key` by running `wardynd -gen-age-key` in a container.
- But it runs **before** MDM has delivered `/etc/wardyn/wardyn.env`, so there is no envelope to read.
- It takes the socket from the **environment** instead, resolving it with the same `wardyn_pick_docker_host` the launcher uses, and refuses with the same "no reachable Docker daemon" diagnostic when nothing answers:

```sh
# Colima (macOS) — the enrolled user's socket, absolute path
sudo WARDYN_DOCKER_SOCK=/Users/alice/.colima/default/docker.sock ./install.sh

# rootless Docker / Podman (Linux)
sudo DOCKER_HOST=unix:///run/user/1000/docker.sock ./install.sh
```

- Either variable works and `WARDYN_DOCKER_SOCK` wins.
- On a per-user runtime set the **same path in `wardyn.env`** as well: enrolment happens once and reads the environment, the converge job runs every 300s and reads the envelope.
- **Decision, recorded:** the unit is **system-scope**, matching the macOS LaunchDaemon.
  - A user-scope unit would resolve the per-user socket for free, but it cannot read `/etc/wardyn` at `0600`, and MDM enrolment targets a device rather than a login session.
  - Fleets on a per-user runtime set one envelope variable instead.

## Upgrade, rollback, uninstall

- **Upgrade is an MDM rewrite of two lines.**
  - `wardyn.env` pins `WARDYN_WARDYND_IMAGE` and `WARDYN_PROXY_IMAGE` by digest; push a new envelope with new digests and the next timer tick brings the stack up on them.
  - No tag moves under the fleet, and the launcher runs `--pull missing`, so a laptop that is offline keeps running what it already has instead of failing to start.
- **Rollback is the previous digest plus a restore of the pre-upgrade database dump.**
  - Push the old envelope back with the old digests, then restore the `pg_dump` you took before the upgrade.

> [!WARNING]
> **Rollback does not roll the database back, and an older `wardynd` refuses a newer database.**
> There are **zero** down migrations.
> The older `wardynd` exits at boot with `this database records N migration(s) this wardynd does not ship`.
> The 300s converge timer and `restart: unless-stopped` turn that into a crash loop on every laptop.
>
> Take a `pg_dump` before you push a digest that crosses a migration (`wardyn support-bundle` is not a dump), and restore it on rollback.
> `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true` starts the older build anyway; it is break-glass and one-way, so read [the upgrade section](OPERATIONS.md#upgrades) first.

**Stopping.**

- `wardyn-desktop.sh down` stops the stack and keeps everything.
- `wardyn-desktop.sh down --purge` additionally destroys the Postgres volume: every run, every recording, and the whole append-only audit log.
- Note the LaunchDaemon (or systemd timer) re-asserts the stack every 300s, so a plain `docker compose down` does not stick — unload the supervisor FIRST, or the next tick brings the stack straight back:

```sh
sudo launchctl bootout system/com.wardyn.daemon      # macOS
sudo systemctl disable --now wardyn.timer            # Linux

# ...then the SAME wardyn-desktop.sh the supervisor was pointed at. install.sh
# registers it at whatever path the bundle sat on when it ran, so use YOUR path:
sudo /path/to/deploy/desktop/wardyn-desktop.sh down            # in-place bundle
sudo /usr/local/lib/wardyn/deploy/desktop/wardyn-desktop.sh down  # .deb/.rpm payload
```

- If you have lost track of the path, the supervisor holds it — `install.sh` substitutes it into both templates at registration: `sudo launchctl print system/com.wardyn.daemon` prints the job's program arguments on macOS, and `systemctl cat wardyn.service` shows the `ExecStart=` line on Linux.
- **Uninstall keeps your data unless you ask otherwise**, matching `dpkg`/`rpm` convention: it stops the stack, unloads the daemon and removes the payload.
- It leaves `/etc/wardyn/age.key` and the Postgres volume in place, so a re-install recovers the device.
- `--purge` removes them.

> [!WARNING]
> **`/etc/wardyn/age.key` deletion is terminal.**
> It is the only identity that can decrypt this device's secret store, it is minted per-device and never rides in an MDM payload, so no copy exists anywhere else.
> Removing it orphans every secret stored on that laptop, permanently.
> That is the intended property — losing one device costs one device — but it means `--purge` has no undo.

- **The one-line install (`install.sh`) has the same lifecycle**, in `~/.wardyn`:
  - re-run the installer at a new version to upgrade (it rewrites the pins in place and leaves your age key, admin token and ports untouched),
  - `docker compose down` to stop,
  - and remove `~/.wardyn` yourself to uninstall — with the same warning, since `~/.wardyn/.env` holds `WARDYN_AGE_KEY` in cleartext.

## Smoke test on a Mac

- This installs the LaunchDaemon with `sudo`, so use a macOS machine you can change. The stack it brings up is the one the compose stack tests on Linux.

```sh
git clone https://github.com/cjohnstoniv/wardyn.git && cd wardyn
sudo ./deploy/desktop/install.sh

# MDM hasn't delivered wardyn.env/secret.env/policy.json yet on a machine
# MDM has not configured yet — stand in for it by hand, using the example + the same demo.json
# ceiling the compose stack itself falls back to:
sudo cp deploy/desktop/wardyn.env.example /etc/wardyn/wardyn.env
# Three expressions, not one. The example ships both image pins uncommented (a
# real fleet needs them), and their @sha256:REPLACE_ME placeholders resolve to
# nothing — so without these the daemon dies on an image pull and the proxy
# sidecar is unresolvable, on the one piece of REAL-HARDWARE evidence this tier
# has. Substitute the current release's digests, or a published tag while you
# are only smoke-testing.
sudo sed -i '' -e 's/\$UPN/you@example.com/' \
               -e 's|^WARDYN_WARDYND_IMAGE=.*|WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.12.0|' \
               -e 's|^WARDYN_PROXY_IMAGE=.*|WARDYN_PROXY_IMAGE=ghcr.io/cjohnstoniv/wardyn-proxy:0.12.0|' \
               /etc/wardyn/wardyn.env
sudo cp examples/policies/demo.json /etc/wardyn/policy.json

sudo launchctl kickstart -k system/com.wardyn.daemon
sleep 5
sudo launchctl print system/com.wardyn.daemon | head -20
curl -fsS http://127.0.0.1:8080/healthz && echo OK
# The API re-marshals types.RunPolicySpec, whose `omitempty` tags drop
# denied_domains/allowed_methods when [] and auto_stop_after_sec when 0 even
# though demo.json spells them out — so a raw diff is red on a healthy stack.
# NORMALIZE drops those three keys from both sides when they carry their zero
# value before comparing.
NORMALIZE='import json,sys
d = json.load(sys.stdin)
for k, zero in (("denied_domains", []), ("allowed_methods", []), ("auto_stop_after_sec", 0)):
    if d.get(k) == zero:
        d.pop(k, None)
print(json.dumps(d, sort_keys=True))'
diff <(curl -fsS http://127.0.0.1:8080/api/v1/policies/default | python3 -c "${NORMALIZE}") <(python3 -c "${NORMALIZE}" < /etc/wardyn/policy.json) || true
```

- That last line should print no diff at all.
- It confirms that a launchd job on a Mac with Docker Desktop or Colima brings the stack up and serves the managed policy. Once normalized for the three `omitempty` keys above, a real content difference still shows.
- Anything else it prints (a launchd load failure, a Colima `WARDYN_DOCKER_SOCK` miss, a healthz timeout) is a failure of the install.
