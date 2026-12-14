> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# The Wardyn boundary: the outermost layer of every run

- The Wardyn boundary is Wardyn's outermost layer. Every run's effective policy sits inside it, super admins' runs included, and the walls of profiles sit inside it.
- The organisation's boundary is everything outside Wardyn (your network, firewalls and accounts). Wardyn never sees it.
- The audit contract is [`docs/AUDIT-ACTIONS.md`](../AUDIT-ACTIONS.md)'s `governance.boundary.write` and `run.break_glass.open` rows.

## Modes

- `no_limits` matches the organisation's boundary, so it narrows nothing. An upgraded install stays in `no_limits`, and every run resolves exactly as before.
- A fresh install's first boot starts the boundary in `hard_limits` with nothing listed and floor `CC1`, which reaches what `no_limits` does, so an admin only adds limits. The boot writes `governance.boundary.seed` once. A boundary a person wrote first is kept.
- `hard_limits` is a Wardyn allow and deny list inside the organisation's boundary.

## What the boundary holds

| Knob | Effect in `hard_limits` |
| --- | --- |
| `spec.allowed_domains` | A run reaches only hosts on this list. A policy that allows all egress is read as this list. |
| `spec.denied_domains` | These hosts are added to every run's deny list. |
| `spec.allow_all_egress` | `false` turns allow-all off everywhere. Naming `allowed_domains` implies it. |
| `spec.min_confinement_class` | Every run's confinement floor is raised to at least this class. |
| `spec.eligible_grants` | A credential grant the boundary's grants do not cover is dropped from the run's eligible grants. |
| `spec.provider_secret_headers` | Gateways whose secret-backed extra headers a run may send: entries `{host, header?, sources?}`, host exact and lower case, at most 64. Absent or `[]` allows none, `no_limits` too ([model gateways](model-gateways.md#secret-backed-headers)) |
| `spec.desktop` | Each direction it blocks (`paste_in`, `copy_out`, `upload`, `download`) is blocked for every run, at resolve and at the seal. An unset direction keeps its default: copy out and download blocked. |
| `spec.data_out` | Every run's data_out rule is at least this strict ([POLICIES.md](../POLICIES.md#data_out)). `blocked` also denies drives, member drives, kept machines and git pushes. |
| `spec.azure_devops_capabilities` | The only Azure DevOps capabilities a run may hold, checked at launch, at each request for a capability the run does not hold, at each approval and credential resolve. `pr` means its three parts. Later ones stay out until listed. |
| `spec.github_capabilities` | The only GitHub capabilities the GitHub CLI and git pushes may use, checked at launch. |
| `limits.max_end_ahead_sec` | No run's end may be set further ahead than this, at create or by a later change, including a run created in `no_limits`. |

A knob the boundary does not name is left as the layers below set it. `contact` names who owns the boundary and how to ask for a change.

## How it narrows

<picture><source media="(prefers-color-scheme: dark)" srcset="../img/nested-limits-dark.svg"><img src="../img/nested-limits.svg" alt="Nested limits, outermost first: the Wardyn boundary, deployment and unit profiles, restrictions, the run's policy, your walls and the wall preset, each only narrowing."></picture>

- The boundary meets the result of the profile chain, the deployment default, a stored policy, an inline policy, an operator's own run and a Record Mode session. It only ever narrows.
- A Record Mode session learns inside the boundary: its allow-all becomes the boundary's allowlist, the boundary's denies are added and its floor is raised. It is never a break-glass run.
- Restrictions and the run's wall preset also only narrow it. The preset is met just after your walls. The policy record names each layer: `deployment`, `unit`, `restriction`, `member`, `operator` (a run no ceiling binds), `personal`, `wall_preset` and `boundary`.
- A policy wider than the boundary is narrowed with a warning (`the Wardyn boundary narrowed <knob>`). A run is never refused for having been wider.
- The run's policy record names the layer `boundary` for each knob the boundary decided.
- At dispatch and revive the final seal meets the run's assembled egress with the boundary again, after every host a launch adds (workspace, clone, component, model and source-control hosts). A host outside its allowlist is cut and its denies are added. If the boundary cannot be read there, the run is sealed to no egress and no desktop direction.
- The seal keeps an explicit `allow_all_egress: false` on its own: with no `allowed_domains` it turns allow-all off and keeps the run's own allowlist, so a paused run that allowed all egress is revived closed.
- A person's own walls ([Your walls](../POLICIES.md#your-walls)) are met into the run one step before the boundary's, so the boundary has the last word. The policy record names the layer `personal` for what they decided.
- The final seal keeps the run owner's denies, blocked desktop directions and withheld credentials beside the boundary's, never their site list. The run's `run.ceiling.reassert` row carries `personal_walls: true` when they acted.
- In `hard_limits` no one can approve an egress request for a host the boundary denies or does not allow. The refusal is `403 boundary_host`.

## Credentials withheld

After the seal, at dispatch and at revive, every credential lane that reaches a host the boundary denies or does not allow is withheld. Revive judges hosts only; `spec.eligible_grants` is applied at dispatch:

- the git broker, when the boundary withholds any host it re-originates to (`github.com`, `api.github.com`, `codeload.github.com`, `*.githubusercontent.com`), with the grant id in the sandbox's env;
- the PAT broker, per host; the GitHub CLI and Azure CLI doors; the Bedrock lane;
- each header injection, a component's interception entry and an MCP server with its harness bindings;
- a model provider's secret-backed gateway header the knob does not list; the run is refused (`provider_header_withheld`).

A revive whose git broker or Azure CLI the boundary no longer allows is refused (`409`); start a new run.

`spec.eligible_grants` binds every grant a run holds, the ones its launch adds included (model provider, workspace, integration and source-control credentials). A grant outside it is dropped at dispatch with its injection, its broker entry and its env or file secret. The run's `run.ceiling.reassert` row carries `boundary: true` and the `withheld_grants` ids, also for a run no profile applies to. `withheld_grants` lists stored grant rows only. A withheld broker lane, the resident AWS SSO session's included, is listed in `dropped_broker_lanes`.

`spec.eligible_grants` cannot name a secret-backed header's grant: `spec.provider_secret_headers` judges it, and `withheld_grants` still applies.

A captured AWS SSO session held in the sandbox (`WARDYN_AWS_SSO_PROXY_INJECT` off) is judged as the `api_key` grant the proxy-injected session gets: its portal host, `x-amz-sso_bearer_token` and `aws-sso-access-token`. So a boundary admits or withholds it alike under either setting. A withheld session's Bedrock lane is dropped.

The mint and redeem doors check the same rules live, before anything is minted: a grant the boundary or the run's profile now withholds is refused with `403 credential_withheld` and a `credential.mint` denied row. If the run, its grants, its profile or the boundary cannot be read, the answer is `503` (`credential_withheld_unread` at mint; at redeem `run_unreadable` or `store_unavailable`, with a `secret.read` failure row); retry. The AWS SSO renewer skips a grant it withholds.

## Source-control capabilities

- The two caps are allowlists. A run holds only what they list, whatever a provider row's `capability_ceiling`, a default profile, a policy, your walls or an approval would give. Omit a field for no cap; an empty list is refused at write.
- Azure DevOps launch: a policy that names a capability the cap leaves out is refused (`ado_capabilities_capped`). A default profile, or access an admin granted a person, is cut to the cap. A cap that leaves nothing refuses the launch.
- Azure DevOps requests: one for a capability the cap leaves out is refused (`capability_capped`) and raises no approval. A held request for one cannot be approved. A `minted_pat` run's tokens are minted inside the capped ceiling.
- A cap saved while a run is going applies at its next credential resolve, within 10 minutes on the cluster and 15 on a runner while the run uses Azure DevOps. If it leaves out a capability the run holds, the resolve is refused (`capability_capped`) and a `minted_pat` run's tokens are revoked. The run needs a new launch for access.
- GitHub: the cap bounds the GitHub CLI at launch and refuses the launch when it leaves none (`github_capabilities_capped`). A cap without `code_write` keeps git pushes from that forge, GitHub or Azure DevOps.
- At launch, a boundary or restriction that cannot be read is a cap that lists nothing. At a credential resolve it is a retryable `503` (`run_unreadable`) and nothing is revoked.
- The dry run lists `provider_rows`: per Azure DevOps provider row, the ceiling and default profile entries the drafted cap removes (`pr` as its parts). It lists no GitHub rows, since those lists live on components and policies.
- The dry run lists `provider_secret_headers`: each provider's header the draft stops.
- Break-glass never lifts the boundary's cap. A restriction's cap follows its people and is lifted for an admin-token run, which captures no restriction. The provider row's ceiling stays the super admin's.

## Changing it

1. Draft the document and send it to `POST /api/v1/governance/dry-run`. Nothing is written. The dry run judges the draft as `hard_limits`, whatever its `mode`.
2. Read the answer. It lists the deployment default, every profile, every stored policy and every assignment the boundary would narrow, knob by knob.
3. Send the document to `PUT /api/v1/governance/boundary`. Pass the `ETag` of your last `GET` in `If-Match`.
   - `PUT` replaces the whole document. `mode` is required (`400 boundary_invalid` without it), so a spec-only edit cannot change the mode.
4. With `WARDYN_GOVERNANCE_SECOND_HUMAN` on, the write is held as a pending change. A second security admin approves it (see [governance-writes.md](governance-writes.md)).

The dry run calls the same function the resolve calls in `hard_limits`, so its report is the effect.

## Break-glass

- The boundary binds every run: the admin token's, local mode's and super admins' included. Break-glass lifts only a profile's walls, never the boundary, and never `spec.provider_secret_headers`.
- An admin-token run is a break-glass run when the boundary is in `hard_limits`, bounds something and a restriction or a unit with its own walls exists. The fresh-install seed bounds nothing and asks no reason. It must carry a reason in the `X-Wardyn-Break-Glass-Reason` header (`wardyn run --break-glass-reason`), at most 512 characters.
- Without a reason the run is refused with `400 break_glass_reason_required`, and so are its preflight and policy preview. With neither the run lifts nothing, so it asks no reason and is not tagged.
- The run record carries `break_glass: true`. The `run.break_glass.open` audit row and the `run.create` row record the reason.
- In `hard_limits`, a run whose confinement class is below the boundary's floor is not dispatched, and a paused one is not revived (`409 confinement_class_conflict`). The run-limit sweep holds every live run to `limits.max_end_ahead_sec`, profiled or not, a break-glass run's included, and a later change to a run's end is held to the maximum as it stands then.

## A virtual machine's own boundary

- A virtual machine run's own kernel boundary meets a `CC2` or `CC3` floor its runner's container runtimes cannot, and the run is recorded `CC3`, the class the boundary's `min_confinement_class` sees ([POLICIES.md](../POLICIES.md#confinement_floors)).
- `WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY=true` (chart value `runner.ignoreVMBoundary`) turns this off for every run, runs no governance profile governs included. A VM run is then recorded at the class it launches at, and the boundary's floor is held against that class.
- A profile's `confinement_floors.ignore_vm_boundary` turns it off for that profile's runs. Either switch alone is enough.

## Not bound yet

| Gap | Follow-up |
| --- | --- |
| Runner placement, concurrent-run caps and door switches | Planned boundary knobs; not held by this document yet. |
| A model credential the deployment holds, not a grant (a host-configured Bedrock key) | Withheld by its host only; `eligible_grants` cannot name it. |

## No core dumps, no attaching

On Linux, wardynd, wardyn-proxy and wardyn-runnerd hold credentials in memory, so each first sets `RLIMIT_CORE` to 0 and marks itself non-dumpable (`PR_SET_DUMPABLE` 0).

- A crash writes no core file, and a `core_pattern` handler receives nothing.
- A process of the same user cannot `strace -p` or attach delve or gdb to it, or read its `/proc/<pid>/environ` or `/proc/<pid>/mem`.
- This is intentional and not configurable.
- On other platforms, such as `wardyn-runnerd` on macOS, the call does nothing and Wardyn applies no equivalent hardening.
- Wardyn does not itself prevent core dumps or same-user debugger attachment there.
