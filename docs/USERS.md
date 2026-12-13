# Wardyn for users

Someone else runs this control plane. You sign in, and you run governed
sandboxes inside the ceiling your admin set. There is nothing to install.

## Signing in

- SSO only — the sign-in screen offers it when the server reports it
  (`/healthz` `sso`).
- There is no admin token; that credential belongs to your operator, not to you.
- Your role is derived at login and stamped into your session.
- If you land on "no Wardyn role assigned," your admin has not mapped you yet — see
  [who-gets-in.md § Multi-user: who can change what](operations/who-gets-in.md#multi-user-who-can-change-what).
- `GET /me` is the ground truth for your own role and your workspace root.

## How long you stay signed in, and signing out

- Your console session ends when your identity provider's sign-in expires, or sooner if your admin set a limit. The account menu shows "Signed in until". Your admin may also send you back through sign-in sooner, or sign out a console tab left idle. These limits are in [ENV.md](ENV.md#wardyn_oidc_session_ttl).
- Using the console can keep the session going, up to a cap your admin sets. A terminal open across a renewal reconnects on its own.
- You may be asked to sign in sooner because an admin ended your session, your access changed, or your access was turned off. The sign-in screen says which.
- When it lapses you sign in again. A terminal you had open closes: the server re-checks it every 30 seconds, and a lapse or a cut ends it. The page you were on, open editors in that tab and the run itself survive.
- **Sign out** clears your cookie and ends every console session you have, in every browser. Your personal API tokens, SSH keys and runs keep working, except a console-launched run still waiting in a pool queue, which fails when it would start.
- Signing out of Wardyn does not sign you out of your identity provider. Signing out of the identity provider ends your Wardyn sessions only when your admin turned on back- or front-channel logout ([ENV.md](ENV.md#wardyn_oidc_backchannel_logout)). On a shared computer, sign out of your work account too.
- A session ends at expiry, at your sign-out, or when an admin, SCIM deprovisioning or one of those logouts cuts it. Signing out or in in one tab updates the others in the same browser at once; another browser or device finds its session ended at its next request.
- A run's idle clock does not stop when your terminal closes. A lapse that closes your terminal leaves the run under its own idle and end limits, which [run lifetime](operations/run-lifetime.md#the-clocks-that-end-or-freeze-a-run) explains. A run with idle stop off never stops for inactivity.

## What you can and cannot do

- The full matrix lives in
  [who-gets-in.md § Multi-user: who can change what](operations/who-gets-in.md#multi-user-who-can-change-what);
  this page does not restate it.
- `GET /me/capabilities` tells you which capability grants you personally hold.
- Your admin can see this page's world for themselves without a second login
  ([docs/operations/member-mode.md](operations/member-mode.md)), so they can usually look at
  exactly what you are looking at when you report something.

**Limit your own runs.**

- Your walls are private limits on every run you start. They only narrow what your admin allows. Set them in Settings or with `wardyn walls`.
- A wall preset narrows one run: `wardyn run --wall-preset <name>`, with `open`, `read-only` or `sealed`.
- See [Your walls](POLICIES.md#your-walls) and [Wall presets](POLICIES.md#wall-presets).

**Autonomy levels (0.8).**

- If your admin has set an autonomy rubric on your profile, it caps what a run
  may do unattended, graded on what your run actually reaches and holds — not on
  you personally.
- Four levels:
  - `L0` (attended — interactive only),
  - `L1` (gated — non-interactive runs are allowed, but a claude-code run's tool approvals are switched from `auto` to `hold`, so the agent still stops for you at every gated call),
  - `L2` (unattended — auto-approval and seeded auto tools are allowed),
  - `L3` (adds `task_mode=exec`, unsupervised execution).
- Below `L3`, an interactive run with a task must use
  `interactive_start=agent`; the shell startup form (`interactive_start` unset or
  `shell`) runs your task at sandbox boot before anyone attaches, and is refused
  (`runs.interactive_start`).
- The level is graded on your run's egress reach, whether it holds a secret and
  how powerful one, and its confinement class.
- The agent you picked does not change the level, though at `L1` it can get a
  non-interactive run refused (below).
- A run whose shape exceeds what your resolved level permits is refused
  `governance_unit`, the same refusal a denied `task_mode` or interactive flag
  already gives you — see
  [denials.md § Every denial that isn't a 404](operations/denials.md#every-denial-that-isnt-a-404).
- A non-interactive claude-code run at `L1` is not refused for lacking
  supervision; it launches with its tool approvals derived to `hold` and the
  create response carries a warning saying so.
- Any other agent (codex-cli, or a bring-your-own image) has no tool-approval
  lane to derive a hold into, so the same run is refused instead (`runs.agent`) —
  launch claude-code, or launch interactively.

Three behaviours that look like bugs:

- A run id that isn't yours answers **404**, not 403 — Wardyn never confirms
  or denies that something exists for a principal who can't see it.
- Your unfiltered `GET /audit` (no `?run_id=`) comes back **empty, not an
  error** — see [Where your runs' audit lives](#where-your-runs-audit-lives).
- **A repository your org's git providers don't cover is refused before your
  policy is read.**
  - Since 0.7.2 an admin says which git hosts — and which org paths on them —
    this deployment clones from.
  - A repository outside that is refused at every door one reaches a clone
    through: onboarding or editing a workspace, scanning or building one, and
    creating a run.
  - Your refusal says the host is not an enabled git provider and tells you to
    ask an admin, and says nothing more, at every door.
  - The allowed addresses are the org's own topology and are never shown to a
    member, and varying the sentence by door would leak the shape of the policy
    one refusal at a time.
  - No `inline_policy` can widen it, because it is not a policy decision.
  - A separate refusal you may also meet — if your admin has turned on the
    `workspace_provider` capability kind — says your work may not come from that
    provider.
  - It names the provider **kind** (`github`, `azure_devops`) only; that one is a
    grant your admin can write.
  - A deployment whose admin has written no provider rows refuses neither.
  - See [What to ask your admin
    for](#what-to-ask-your-admin-for).

## Onboarding your own workspace

- Members have owned their own workspaces since 0.6 — look for the Workspaces
  entry in the console nav.
- A `local_dir` source must sit under a root your admin configured
  (`WARDYN_USER_WORKSPACE_ROOTS`, or a per-member map that **replaces** the
  shared list for you) — see [ENV.md](ENV.md).
- Unset means you may mount no host directory; that is fail-closed by design, not
  a bug.
- A folder can sit on your own runner instead
  ([how](operations/hybrid-laptops.md#a-workspace-folder-on-your-runner)). Such
  folders are checked by their runner when the run starts, not scanned by Wardyn.
- `GET /me` shows the root or roots that apply to you — a hint for the console;
  the server enforces the boundary when a mount binds.
- Writability is a second, separate gate.
- Offboarding — handing a workspace back to your admin — is an admin action
  (`POST /workspaces/{id}/reassign`); see
  [who-gets-in.md § Multi-user: who can change what](operations/who-gets-in.md#multi-user-who-can-change-what).

## Your drive

- A **drive** is persistent storage your admin registers once and allocates to
  you, to a group you are in, or to everyone.
- It is not a workspace — you do not onboard it, it holds no repo, and it is not
  something you can add yourself.
- It mounts at `/home/agent/drive`, and it is yours alone: a run sees **your own
  directory** inside the drive, never the drive's root, and Wardyn binds nothing
  named for anyone else.
- What your share's administrator does above that directory is theirs (the
  [threat model's residual #33](../threatmodel/THREAT-MODEL.md)).
- `GET /me` is the ground truth for what you have, and it answers in **three**
  keys, not one.
- The last two are **always present**, so a missing key means an older daemon
  rather than "nothing is wrong":
  - `user_drive` — your allocation, or `null`.
  - `user_drive_denied_by_unit` — the **door**: the name of the governance
    profile that refuses to mount a drive for you, or `""` when none does.
  - `user_drive_unavailable` — `""` when Wardyn could answer. Any other value is
    one of six tokens saying it could **not**, and which remedy that implies:
    - `groups_snapshot_stale` — your group membership cannot be read, so an
      allocation may exist and be invisible to this answer. Sign in again; until
      you do, a launch that asks for the drive is refused (`403`).
    - `user_type_unknown` — the user type you signed in with no longer exists
      (an admin deleted it), so which drive your type is given cannot be told.
      Ask an admin to give you another type, then sign in again; until you do, a
      launch that asks for the drive is refused (`403`).
    - `unmountable` — an allocation exists and this deployment cannot bind it: a
      directory that is not on the share, or a name that cannot name a directory.
      An admin's fix, not yours; a launch is a `422`.
    - `drive_subject_unsupported` — no directory name is derived from your
      sign-in name. An admin sets a directory name for you; a launch is a `422`.
    - `unavailable` — your allocation could not be read at all. A launch is a
      `500`; try again, and tell an admin if it persists.
    - `governance_unavailable` — your ceiling could not be resolved, so whether
      the door is open is unknown. Nothing is wrong with the allocation itself,
      and a launch is refused rather than guessed at.
- So `user_drive: null` on its own **no longer means** "nothing is allocated to
  you".
- It means that only when `user_drive_unavailable` is `""`; in the five states
  above the obvious reading — ask an admin for an allocation — is the wrong one,
  which is exactly why the third key exists.
- **It mounts only when you ask, per run.** New run's Workspace card carries a
  checkbox — "Mount my drive" — and nothing mounts without it.
- What the request carries is a flag (`drive.enabled`), never a path: the server
  resolves which drive and which directory from the identity you signed in with.
- So there is no drive name, directory or size for you to type, and nothing you
  can point somewhere else.
- **Read-only is the default, and you can only narrow it.** When your allocation
  is writable the checkbox is joined by "Mount read-only for this run", so you can
  take the safer posture on a run you don't trust.
- The line under the checkbox says which one you're getting — either
  "What a run writes there persists to your next run."
  or
  "A run can read it and never change it."
- There is no toggle the other way: `read_only: false` against a read-only
  allocation is refused, never quietly honoured, because a run you believed was
  writable would only reveal itself when the work failed to persist.
- **A change your admin makes reaches you at your next run, not this one.**
  Pausing your allocation, resizing it, or changing its mode takes effect the next
  time you launch; a run already dispatched keeps what it mounted.
- Where the checkbox would be, a paused allocation reads
  "Your drive is paused by your admin."
  and a launch that asks for it anyway is refused.
- One exception is slower: a drive allocated to a **group** reaches you when you
  next **sign in**, because your group membership is read once, at login.

**The refusals you can see**, at launch and, because `POST /runs/preflight`
resolves your drive the same way, in a dry run too:

- `drive: no user drive is allocated to you — ask an admin for an allocation`
- `drive: your allocation is paused by an admin`
- `drive: your allocation is read-only; read_only:false cannot widen it`
- `drive: directory <yours> does not exist on the share — ask an admin to create it`
  — a share drive only; Wardyn never invents a directory inside somebody's NAS.
- `drive: your <claim> cannot name a directory (lowercase letters and digits, then . _ -, up to 63 characters) — ask an admin to set your directory name`
  - On a **Kubernetes** deployment the rule is stricter and the refusal says so,
    appending `(on a Kubernetes deployment the rule is stricter: no _, and it may not end in - or .)`:
    a directory name there becomes part of a volume-claim name.
- `drive: this deployment cannot mount your drive (<why>)` — the drive is real;
  this deployment's runner cannot bind it.
- `mounting a user drive is not allowed by your governance profile "<name>". Launch without drive.`
  — the one **403** of the set, and the only one that is audited.
  Before you launch, the console shows it where the checkbox would be, as
  `Your governance profile "<name>" does not allow mounting a drive.`

- The first six are **422s** and none of them is audited: you were authorized and
  simply had nothing to mount.
- `/home/agent/drive` is also reserved — a policy that names it as a
  `workspace_mounts` target is refused with
  `workspace_mounts[0]: target /home/agent/drive is reserved for the user drive`
  (see [POLICIES.md](POLICIES.md)).
- Preflight checks the **allocation**, not the substrate: a drive
  whose storage the runner cannot actually provision still passes preflight and
  fails when the run is dispatched.
- **The size you are shown is an allocation, not a quota.** Quoted as the console
  quotes it:

> Wardyn never enforces a drive's size itself. On Kubernetes the size is the volume request and the storage class decides whether it binds — block disks do, network-share provisioners do not. On Docker a managed drive has no byte cap, the same gap disk_mib has. A share is bounded by its own quota. The size you see is the allocation, not a guarantee.

- So treat a full drive as something to notice, not something Wardyn will stop for
  you, and do not rely on the number as a backstop.
- **Two more things that are not promises.** Your concurrent runs mount the *same*
  drive — two agents writing one directory can corrupt each other's lock files, and
  Wardyn does not warn about it.
- And there is no self-service reset: a drive you have poisoned is reclaimed by
  your admin with a documented command, so ask.

### Agent config from a drive

- Put skills, commands, agents and a `CLAUDE.md` under `.claude/` in your drive. Put Codex's `AGENTS.md` under `.codex/` and its skills under `.agents/skills/`.
- Attach the drive with `agent_config: true`, and the run starts with them, with no image change. A preset or template may set it. Review shows which drives load agent config.
- What the image or the repository already has wins, by name. A skill and a command share one name. An agent is named by its front matter `name`. An earlier drive wins over a later one.
- Only those folders are read. `rules/`, `output-styles/`, settings, plugins and credentials are not, and a `CLAUDE.md` `@` import is not followed. Nothing is written to the drive.
- A link, a special file, an unreadable entry, more than 8192 entries, more than 16 folders deep or more than 128 MiB means nothing is taken from that drive. The run's output says why.
- Entries are installed one at a time and never replace what is there. The run's output and the `run.agent_config.load` audit row say what was asked and what was installed.
- If the repository links `.claude/skills`, `.claude/commands` or `.agents/skills` elsewhere, no skill or command from a drive is installed, and the drive shows as partial.
- Repository names are compared in the start folder and above it, up to `~/work`, not below the start folder.
- An image whose `HOME` is not `/home/agent` refuses every drive with `path`.
- It is read when the sandbox starts. A change to the drive mid-run reaches the next start.
- A team drive works the same way. Everyone who can write to it, their runs' agents included, decides what your run loads. So does whoever wrote the preset or template you launch from. A shared template or preset that carries the flag lets every writer of that drive change what its runs load, after the template was written.

## Your first run

- Launching and killing a run is yours to do.
- Your `inline_policy` is clamped to your admin's ceiling — `POST /runs/preflight`
  previews exactly what launch will do, through the same clamp.
- So read its warnings: a dropped grant or egress host is told to you there,
  before the run starts.
- The field reference lives in [POLICIES.md](POLICIES.md); this page doesn't restate it.

## Deciding an egress approval on your own run

- You may decide an `egress_domain` approval on a run you own.
- `credential` and `tool_call` approvals stay admin-only regardless of who owns
  the run — see [OPERATIONS.md](OPERATIONS.md) for why.
- Two `tool_call`s on a run you own are the exception. You may decide an Azure DevOps access request up to the ceiling an administrator set, and approve once an MCP call a tool rule marks `approve_each`.
- If your deployment sets `WARDYN_EGRESS_SECOND_HUMAN=1`, you cannot decide
  your own run's egress approval yourself.
- That's four-eyes working as intended, not a failure.
- The same holds for your own run's Azure DevOps access request or MCP call if it sets
  `WARDYN_CAPABILITY_SECOND_HUMAN=1`: then someone else must decide it.

## Support sessions

- When your deployment turns on [support sessions](ENV.md#wardyn_support_sessions), a super admin can ask to help inside your running run. The run page shows a banner when they ask.
- Read their reason, tick the doors you allow (`terminal`, `commands`, `files`, `forward`, `web_apps`, `desktop`), pick 15, 30 or 60 minutes, then accept or decline. Nothing opens until you accept, and every door stays closed unless you tick it.
- Help cannot be extended: more time needs a new request. A request nobody answers lapses after 15 minutes.
- End now on the banner stops the helper opening anything new at once. A terminal, SSH or web session they already have open, or a command still running, closes within about 35 seconds. The helper, a security admin and the end of your run end help too.
- The consent screen says what is recorded. A terminal is recorded as any terminal is; commands, files, forwards and web apps never are.
- The helper cannot decide an approval your run raised after their request, even once help ends.
- From a terminal, `wardyn run support status <run-id>` shows who asked and why, and `accept <run-id> <grant-id> --doors terminal --minutes 30`, `decline` and `end` answer it. A helper asks with `request <run-id> --doors terminal,commands --reason "..."`.
- `request`, `accept` and `decline` need a CLI sign-in as a person. As the run's owner you may also run `status` and `end` with a personal token.

## Who approves a governance change

- If your deployment sets `WARDYN_GOVERNANCE_SECOND_HUMAN`, an administrator's change to who may do what:
  - a governance profile or assignment, a capability grant, the enforcement map,
  - a value's availability, a user type's priority, a role mapping, a key-domain assignment,
  - the egress baseline, a service identity's create, sponsor change or prewrapped prefix grant, inbound federation's turn-on or a trust's create, the local credential delivery policy,
  - a runner pool's use policy, a remote-hosted runner's people policy, or that runner's add to or removal from a pool a use policy covers, a runner's trust class, or a run's node record,
- It is held as a pending change until a second administrator approves it.
- Members propose and approve nothing here; these tiers do:

| Role | May approve |
|---|---|
| Security admin | profile, assignment, grant, enforcement, availability, user-type priority, key-domain assignment, egress baseline, service identity, inbound federation, local credential delivery, pool use policy, runner people policy, runner trust class and run node record changes, super admins' included. Prewrapped prefix grants included. |
| Super admin (`admin`) | everything a security admin may, role-mapping changes, and a remote-hosted runner's add to or removal from a pool |
| Member | nothing |

- Nobody approves their own change, and a second sign-in of the same person (the same email) does not
  count as a second human.
- If you are waiting on a change, ask a second administrator to review it:
  [OPERATIONS.md](OPERATIONS.md) "Four-eyes on governance writes: a walkthrough" has the steps.

## SSH keys

- `wardyn ssh-key ensure` registers your key; `wardyn run ssh <run-id>` attaches to
  a run you can reach.
- The full surface — registering, connecting, sftp, port
  forwarding, VS Code Remote-SSH, scripted access — is
  [SSH.md](SSH.md).

## Personal API tokens

- `wdn_` tokens are yours: independently revocable, shown once, minted at
  `POST /me/tokens`.
- Use them for scripts.
- Never share the admin token — you don't have it, and you shouldn't need it.

## Custom components

- A component is a set of hosts and secrets you add to one run: an API the agent should reach, with the key it needs.
- You can attach an organisation component your admin granted you, save one of your own (`POST /me/components`), or write one inline in the run.
- Defining your own is on unless your admin turned it off for you. A refusal says `Custom components aren't turned on for you. Ask your admin.`
- An organisation component you are not granted answers `This component isn't available to you. Ask your admin.`, whether or not it exists.
- A secret a component delivers is your own: store it first with `PUT /secrets/<name>`, signed in as yourself. Saving answers `requirements` naming any you still need.
- A `header` secret is added by the egress proxy and never placed in the sandbox. An `env` or `file` secret is readable by any code that runs there ([CREDENTIALS.md](CREDENTIALS.md)).
- Your admin may turn off `env` and `file` delivery, or limit a run that carries a component you defined to a lower autonomy level.
- A component that names an IP address, a host that serves a model, or a host that already carries a credential on the run is refused.
- Details for admins: [custom-components.md](operations/custom-components.md).

## Run templates

- A template is a run setup you save to reuse (`POST /api/v1/templates`). Yours are only yours; your organisation's
  are offered to everyone; a group's are offered to its members.
- You can publish to a group when you are in it and an admin made you one of its template managers.
- A shared template shows the names of what it uses (a secret's name, a workspace), never a value.
- Readers of a shared template are not told who published it.
- Your own templates are erased with the `run_setups` scope of an erasure.
- Your stored preferences, such as the pool you default to, are erased with the `runner_pools` scope of an erasure and by a SCIM purge.

## Where your runs' audit lives

- `GET /audit?run_id=<your run>` — reachable from the run's Audit tab in the console.
- Leave off `?run_id=` and you get an empty `200`: a collection
  endpoint's answer when it has nothing scoped to show you, not an error.
- The action vocabulary is [AUDIT-ACTIONS.md](AUDIT-ACTIONS.md).
- If a run used an organisation component's shared secret, the audit rows and the grant list you read for your own run leave out that secret's name. Administrators and security administrators read the rows as recorded.
- An admin may replay your runs' session recordings. Each replay writes a `recording.read` row to that run's audit, so you see it here. An admin reading your terminal text through a run's output (a pane snapshot, or output recovered from the recording) writes a `run.output.read` row there too.
- If your laptop is one your organisation enrolled into a remote control plane,
  this same audit trail is also forwarded upward into the organisation's own table.
- This is automatic, admin-configured, and nothing you do here changes it.
- It does not change where you read your own runs' audit: it is still this
  page and this endpoint.

## Model providers (0.8)

- Your admin sets up one or more model providers (Settings ▸ Model
  providers), and your model credential is your own, whatever kind the provider is:
  - an Amazon Bedrock SSO sign-in, a Claude subscription sign-in, a typed
    Anthropic, OpenAI or Bedrock API key, or a token for your admin's own gateway.
- You connect it yourself — nobody else's runs can use it, and you are
  never served an admin's credential in its place.
- If your admin set a base URL on a Claude-subscription provider, your sign-in token is sent to that gateway rather
  than to Anthropic.

- **Where you see it.** In the User view only (not on Getting started), a banner names a provider that is the default for one of your harnesses and still needs you:
  - no key or token is available for it (it may never have been added, or been removed or unreadable since),
  - or (Bedrock SSO only) your sign-in is expiring or no longer works;
  - a provider nobody defaults to is not an alarm even if you never connected it.
  - Two or more needing you collapse to one "N of your model connections need you" line with a Review link, rather than naming each.
  - `GET /setup/status`'s `model_providers` and `provider_access`
    are the same answer, if you are scripting.
  - One row per provider you may use, each with its own state (`not_configured`, `expiring`, `expired_signin`,
    `live`, or `not_applicable` when you have no credential namespace of your
    own, such as the admin token under OIDC).
- **A sign-in kind** (Bedrock SSO, Claude subscription) opens a short-lived
  login sandbox against your admin's own configuration — the access portal,
  region, and (Bedrock) the pinned account and role.
  - It stores what it captures under your own principal, as the AWS sign-in flow below describes.
- **A typed key or token** is stored write-only, under your own namespace,
  with `PUT /api/v1/model-providers/{id}/credential` (`DELETE` to remove it) —
  the console's own "Add your key" / "Add your token" door calls the same
  route.
  - Nothing ever reads a stored value back; `provider_access` reports
    only whether one is present.
- **Launching a run** chooses your provider in this order: the provider you name on the request, else your workspace's pin, else the agent's own default, else the fallback below.
  - When exactly one provider is left that serves the agent, that one is used; two or more with no usable default refuses the run so you choose.
  - For a Claude subscription, a typed key/token, or a Bedrock API key, the
    credential injected is yours, proxy-side, and never resident in the
    sandbox.
  - A Bedrock SSO sign-in is the exception. Unless the proxy re-signs the
    run's AWS hosts (`WARDYN_AWS_SIGV4_AT_PROXY`, on by default), the in-sandbox
    AWS SDK derives short-lived role credentials that stay in the sandbox for the run
    ([how a credential reaches a run](CREDENTIALS.md#a-cloud-credential-made-inside)).
    Your SSO access token stays at the proxy.

## Your model connections

- Add your own credential for a provider from Settings ▸ Your model
  connections in the console.
- One row per provider your admin enabled for your
  agents, each with its own sign-in or key button.
- There is no `PUT /secrets`
  step: `PUT /secrets/<name>` refuses the model-credential names
  (`anthropic-api-key`, `openai-api-key`, `bedrock-api-key` and the three AWS
  SigV4 names `aws-access-key-id`, `aws-secret-access-key`, `aws-session-token`)
  and points you back at Settings → Model providers.
- Your own row is visible only
  to you and to your own runs — another member can never read or inject it, even
  by naming it in their own inline policy.

**Per-person credentials: `owner_only`.**

- Any stored secret a grant names —
  an `api_key`, `git_pat`, `ssh_key`, `env_secret` or `file_secret` grant — resolves your own row
  first and, if you have none, the operator's row of that name.
- For a credential
  that belongs to one person (a personal access token, a personal API key) that
  fallback hands the admin's identity to everyone who has not stored their own.
- So the grant should say `"owner_only": true` (see
  [POLICIES.md](POLICIES.md), the eligible-grant fields).
- Such a grant reads your
  row and nothing else: with no row of your own the launch is refused and says
  which secret to store.
- Store it under the same name via `PUT /me/secrets/<name>`
  (`wardyn secret set <name> --personal`), signed in as yourself, and launch again.
  - That route writes your own row whatever your role or view; it never writes the operator's.
  - `GET /me/secrets` lists your own names, and `DELETE /me/secrets/<name>` removes one.
  - The admin token and local mode are no person, so they get `403` `secret_personal_needs_person`.
- A shared service credential is stored the same explicit way, by the operator tier only:
  `PUT /shared-secrets/<name>` (`wardyn secret set <name> --shared`).
  - Its audit row says `scope` `shared`; your own writes say `personal`.
- The older `PUT /secrets/<name>` keeps working unchanged and still follows your role
  (an admin's write lands in the operator namespace); new automation should name the route it means.
- Nothing is moved between namespaces for you: an existing secret stays where it was written.
- A stored policy an admin writes may name a secret nobody has
  stored yet — each person's run checks their own.
- Ask your admin to mark
  per-person grants `owner_only`; the run's `credential.mint` audit row
  (`secret_scope`: `own` or `operator`) shows which row a mint used.

- **Signing in to AWS yourself.**
  - For a Bedrock SSO provider the AWS session a run authenticates with is YOURS, and you sign in for it.
  - The "Sign in to AWS" action beside your model-access chip shows AWS's verification link and code
    against the ADMIN'S access portal (never one you choose). You approve it in your own browser, so check that
    the code there matches the one on screen and approve only a sign-in you started.
    Wardyn stores your AWS session (access token, refresh token and client registration) under your own principal.
    Where the provider pins no account and role, the console lists the ones AWS assigns you and you choose one;
    the limit to that one account and role is Wardyn's own.
  - An operator who set `WARDYN_AWS_SIGNIN=sandbox` keeps the older sign-in, which opens a short-lived login sandbox
    instead. That value is removed in 0.13.0.
  - Nobody else's runs can use it, and you
    are not served an admin's if you have none.
  - Renewal is Wardyn's while the session lasts; once the refresh token is spent or
    your identity provider revokes it, you sign in again.
  - **If your SSO session reaches several AWS accounts, the admin pins which account and role that provider may use**:
    - so you are never asked to guess which of your entitlements the model lives in,
    - and a sign-in that cannot reach the pinned pair is refused on the login terminal (`wardyn: aws sso credential rejected: …`) rather than quietly capturing the wrong one;
  - If nothing is pinned and your session reaches more than one, the sign-in asks you to choose.
  - This sign-in is yours alone — your admin's own API calls, made with the shared admin
    token, cannot sign in on your behalf or read your model access for you.

## What is kept about your stored credentials

- `GET /secrets` shows names only, `mine` included — never a value, not even
  your own; nothing you or your admin ever store is read back through the API.
- Rotating a value (setting it again under the same name) or removing it
  (`DELETE /secrets/<name>`) takes effect within minutes for a run already
  going, not just the next one.
- The proxy re-resolves an injected stored key
  from the store every ten to fifteen minutes and drops it at once on a
  definitive refusal (a short grace covers a transient store outage only).
- The one exception is an approval-gated grant, which is minted once and stays
  static for that run's whole life.
- Your admin can erase every credential in your namespace in one step.
- Once that runs you keep nothing recoverable through Wardyn, though a database backup
  your organisation took beforehand is a separate question its own retention
  answers, not something erasing your namespace reaches into.
- A registered runner keeps your sign-in name, and its registration token's maker's, while it exists;
  a retired service identity keeps you as sponsor. Erasing your records removes neither; a SCIM purge
  revokes your runners and deletes your invitations.
- Wardyn does not revoke your sign-in at AWS, Anthropic or Entra: it stays valid
  there until you, or your admin at the provider, revoke it. The one thing it
  revokes upstream is a token it created for you in Azure DevOps (`minted_pat`),
  on pause, at the run's end, on disconnect and on offboarding
  ([AZURE-DEVOPS.md](AZURE-DEVOPS.md#how-a-runs-token-lives-minted_pat)).

## What to ask your admin for

- **Model access.** Ask your admin to add a model provider for your agent
  (Settings ▸ Model providers); then connect your own credential for it — see
  [Your model connections](#your-model-connections) above.
- **A git provider your repo's host is on.**
  - If onboarding a repository or
    launching a run against it is refused because its host is not an enabled git
    provider, only an admin can fix it.
  - That means enabling a provider row for that host,
    or adding the org path your repository sits under to a row that already
    covers it.
  - Give them the repository's full clone URL: the rows are matched by
    host and by URL prefix, so `https://dev.azure.com/acme` and
    `https://dev.azure.com/acme-labs` are two different answers.
  - Azure DevOps has no shared
    administrator token: a run uses your own credential.
  - On an organisation backed by Entra ID you connect
    once, when you sign in to Wardyn.
  - Wardyn creates a short-lived token in your name for each run (or,
    where your admin chose it, uses your Entra sign-in or a token you add yourself under Settings).
  - On
    Azure DevOps Server you add your own token under Settings, for git only — see
    [AZURE-DEVOPS.md](AZURE-DEVOPS.md) for what that looks like.
  - If
    instead the refusal says your work may not come from that provider, ask for a
    `workspace_provider` capability grant naming it.
- **A custom sandbox image** — an `image` capability grant, for that exact image or for a registry prefix such as `registry.example.com/team/*`.
- **A workspace root**, if you don't have one yet.
- **A wider egress ceiling** — the stored policy is your admin's to change,
  not yours.
- **A drive, a writable drive, or a bigger one** — all three are allocations
  only an admin writes; see [Your drive](#your-drive).
- A drive that has gone
  wrong is reclaimed by an admin command too, so ask for that rather than
  looking for a reset.
