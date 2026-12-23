> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Capabilities: what one member, or one group, may do

The ten capability kinds, the precedence that resolves them, and the group snapshot's
ceiling. One sentence is the doctrine: a capability bounds what the MEMBER chose, never what
the ADMIN pre-authorized.

- The [three-role split](three-roles.md) is deployment-wide.
- A profile's limits (`max_concurrent_runs` and the two launch modes it can refuse) are not capabilities: they bind only the people the profile is assigned to.
- A **capability grant** is per-human: a row naming a *subject*, a *kind*, a *value*, and an effect of `allow` or `deny` (`capability_grants`, migration 0042), with a per-kind **enforcement switch** beside it (`capability_enforcement`).
- A capability grant is standing consent. [Delegation](delegation.md) sets it beside session and one-time consent, and says when a running run loses each.
- One sentence is the doctrine, and every rule below follows from it: **a capability bounds what the MEMBER chose, never what the ADMIN pre-authorized.**
- So a stored policy, a workspace's own requirements, the hosts a workspace scan seeded, the model provider's own egress, and the grants `applyWorkspaceRequirements` re-adds at launch are all left untouched no matter what a member holds.

- **The ten kinds** — a closed set, written down once in Go (`capabilityKinds`, [`internal/api/capabilities.go`](../../internal/api/capabilities.go)) rather than as a schema CHECK:

| Kind | Value | Direction | What it bounds, and where |
|---|---|---|---|
| `egress_host` | host (`:port` dropped) or `*.suffix` wildcard | narrows | which host a member may **decide** an `egress_domain` approval for (`authorizeUserDecision`, [`internal/api/approvals_decision_scope.go`](../../internal/api/approvals_decision_scope.go)), and which hosts survive on a member's own `inline_policy` allowlist (`narrowUserInlinePolicy`, [`internal/api/inline_policy_bounds.go`](../../internal/api/inline_policy_bounds.go)) |
| `secret` | exact secret name | narrows | which stored secret a member's own `inline_policy` grant may reference — both refs of an `ssh_key` grant, key and `known_hosts` — and which names `GET /secrets` lists back to them (`handleListSecrets`, [`internal/api/secrets.go`](../../internal/api/secrets.go)) |
| `workspace` | workspace uuid | narrows | which onboarded workspace a member may name on `POST /runs`/preflight (`denyUserRequest`, [`internal/api/runs_create_validate.go`](../../internal/api/runs_create_validate.go)) |
| `image` | exact image ref, or a registry prefix `host/path/*` | **widens** | which custom sandbox image a member may launch at all — without a grant, none (same seam) |
| `agent` | exact `--agent` string | narrows | which agent/harness a member may launch (same seam). Deliberately NOT constrained to the harness catalog, at the gate or at the grant write: `WARDYN_AGENT_IMAGES` custom agents are supported, so a catalog check would make an operator's own entry unwriteable |
| `workspace_provider` | exact git provider row id | narrows | which git provider row a member's repositories may come from; see [`workspace_provider`](#workspace_provider) |
| `model_provider` | exact model provider id | narrows | which model provider a person's run may use; see [`model_provider`](#model_provider) |
| `feature` | `ssh_key`, `api_token`, `custom_component`, `service_attach`, `self_host_runner`, `inbound` or `gpu` | narrows | whether a member may add an SSH key, take an SSH ticket (`ssh_key`, while `WARDYN_SSH_TICKETS` is on), mint an API token, define a custom component, enter the runs of a service identity they sponsor, mint a token for a runner of their own or declare an app other people and services can call; see [`feature`](#feature) |
| `policy` | stored policy uuid | narrows | which stored policy a member may select for their own run (`policy_id` on `POST /runs`/preflight, `denyUserRequest`, same seam) |
| `component` | org component uuid | narrows | which org component (an admin-written row) a person may attach to their own run (`componentAttachRefusal`, [`internal/api/components_authz.go`](../../internal/api/components_authz.go)) |

- `policy` bounds the choice only: the selected row is still bounded by the member's ceiling, and a run that names no policy is not gated. The id is checked before the row is read, so an ungranted id is refused whether or not it exists.
- An org `component`'s id is restricted ("Available to") from its create, so nobody may attach it until an allow row names it; a wildcard allow does not. A component a person defines themselves is the `feature` value `custom_component`'s question, not this kind's.

- A withdrawn `component` grant reaches a running run at its next credential mint or redeem, and its next gateway token for an organisation MCP server: each is then refused `capability_component`. A run that carries a component its owner defined is asked the `custom_component` feature at the same doors, and is refused with the same reason, `capability_component`. A grant held through a group counts by the groups of the owner's last sign-in, less any a SCIM removal has taken out since. For a run a portal launched, that is their last token exchange through that portal. An exchange refused because the person is no longer in that portal's group still takes out of that record each group its verified token no longer carries; it never adds one. One refused before that, at sign-in admission, changes nothing. An owner with no such record keeps only a grant to them, their user type or everyone, and any deny of the component refuses. That lasts until they sign in again, or for a portal's run until their next token exchange through that portal. A run started with the admin token is not asked. Nor is an admin's own run while admin runs are not governed, unless a portal launched it or the groups of their last sign-in no longer make them an admin. A partial group list never makes them an admin by the default role alone. The component's hosts stay open until the run ends or a live egress edit denies them. A launch, revive or extend asks the component question again. A stored key behind an approval is refused when a policy, ceiling, boundary, preset, template or governance overlay save adds or changes it; a launch that carries one, inline or by overlay, runs with the key left out; one saved earlier is never injected and its mint holds no key.
- `*` as a value matches everything of that kind, spelled the same way for all ten.
- `integration` is no longer a kind: a run's `integration_id` is refused with a `422` for everyone, so there is nothing left to gate. Its stored grant rows are inert, and a new one is refused.
- `egress_host` values are matched by `entryCoversAny` ([`internal/api/artifact_redirect.go`](../../internal/api/artifact_redirect.go)):
  - the *same* matcher that decides whether one allowlist entry covers a host, deliberately not a second one, because two host matchers that disagree is how a deny gets bypassed by a port suffix.
- Every other kind is an exact compare.
- A **deny** on `egress_host` asks that matcher in BOTH directions and bites whenever the two sets intersect: `deny secret.example.com` stops a member asking for `*.example.com`, `deny *.corp` stops one asking for `evil.corp`.
- An allow still has to COVER the request outright — a half-overlapping grant permits nothing — and `*.example.com` never covers `example.com`.
- Grant values are shape-checked at write time by the same validator every `allowed_domains` ingest uses, so a value that could never match is a `400` rather than a row that quietly does nothing.

- `devcontainer_repo` is **not** a kind and stays unconditionally admin-only: it hands attacker-authored build configuration to the image builder.

- **Precedence — the order is the design** (`capAllowed`, same file):

1. **admin, admin token, and local mode are exempt.** A capability bounds a member; the admin tier is the one writing the grants.
2. Any matching **deny** ⇒ refused.
3. Any matching **allow** ⇒ permitted.
4. The kind is **not enforced** ⇒ permitted. A restricted value counts as enforced, so this step never opens it (see "Available to" under the endpoints).
5. Otherwise ⇒ refused.

- There is no user-over-group precedence: a deny anywhere wins, because "Bob's user allow overrode the group deny" is a breach report.
- Deny sits *above* the enforcement switch on purpose, which makes deny rows the adoption on-ramp: blacklist one host for one contractor without flipping the whole deployment fail-closed.
- A store error is never permission — the request answers `500`.

- **The widening kind reads the same rows the other way.**
- For `image` (`capGranted`) an unenforced kind is *refused*, not permitted.
- Both directions obey "an upgrade with no configuration changes nothing".
- So `image` needs *both* the switch on and an exact-ref grant or a registry-prefix grant (or `*`); the other nine need only the absence of a deny until you enforce them (a value an admin restricted, as a new organisation component is, also needs an allow row naming it).
- **An `image` grant may be a registry prefix**, such as `registry.example.com/team/*`: a prefix of the reference as typed.
- It matches `registry.example.com/team/app:1`, `…/app@sha256:…` and `…/sub/app:1`, but not `registry.example.com/team`, `…/teamx/app` or `…/Team/app`. Whole path segments, case-sensitive, nothing normalised: `docker.io/library/*` does not cover `nginx:1`.
- It must start with a registry host and end in one `/*`, with no tag, digest, uppercase letter, `..` segment or other `*`; anything else is refused `400`. A stored row that breaks these rules matches nothing.
- A deny prefix overlaps every ref it matches and every prefix above or below it.
- A deny covers other spellings of the same registry and image (capitals in the host, `:443`, Docker Hub short names such as `nginx`); an allow covers only the spelling written.
- "Available to" stays exact: a prefix never opens a restricted image, or another tag or digest of its repository, only an allow naming it does.
- A prefix over mutable tags is weaker than an exact digest ref.
- **Digest rule (`images.require_digest`, off by default).** With it on, a member's image must be pinned by digest, `image@sha256:<digest>` (a tag beside the digest is fine).
  - It sits on top of the grants, not instead of them: a prefix grant or an exact grant on a tag ref still needs the run to name the digest form, and `*` does not lift it.
  - It applies to the image a member names (`image`) and to the base image of a workspace the run attaches or its policy carries, whoever owns the workspace. A run that names no image keeps the agent's convention image, which an operator sets.
  - A refused run answers `403` with reason `image_digest_required` and a sentence that names the setting and shows the form.
  - **Operators are not bound by it**, as for other governance. While it is on, an operator's run.create audit row carries `image_digest_exempt: true` when its image is not pinned. An SSO admin is bound when `WARDYN_GOVERN_ADMIN_RUNS` is on.
  - It is checked when a run is created, previewed (Review), or starts after waiting in a queue, and for a service identity's run, which is a member's.
  - Reviving or restarting a run checks it again, on the image the run's create checked and under the rule as it is then. A run whose image was not pinned, made while the rule was off or before this release, is refused until a new run starts. The run owner's authority decides: an operator's run stays exempt, marked `image_digest_exempt` on the run.revive row, and an admin reviving a member's run is bound as the member. Extending a run does not check it.
  - Set it with `PUT /api/v1/site-config` (`"images": {"require_digest": true}`); a body that omits `images` keeps the stored value, and the change is on the `site_config.write` audit row as `images_require_digest`. There is no console control yet.
  - It reads only the reference as typed: it does not look the image up in a registry, and it cannot verify a signature. To require a signature too, see [image signature checks](image-signature-checks.md). For cluster-side enforcement, see [image admission](image-admission.md).
  - Not run in CI against a real cluster or registry: the tests cover the control plane's decision.
- That rule is also why `agent` narrows rather than widens:
  - launching an agent is something every member could already do,
  - so a widening kind would refuse every member run on every deployment that has not enforced it — i.e. all of them on upgrade day.

- **Default posture: an absent enforcement row is off.**
- With no rows written, a deployment behaves as it did before capabilities existed.
- Turning `workspace` on with no grants written locks every member out of every workspace at once; write the grants (or the targeted denies) first, then flip the switch.

- **Subjects, and the group snapshot's ceiling.**
- A grant's `subject_type` is
  - `user` (matches **either** the lowercased OIDC `sub` **or** the email — an admin writing a grant shouldn't have to guess which the IdP made authoritative; a deny on either identity hits, while an allow on the email counts only when sign-in vouches for the email: [`WARDYN_CAPABILITY_GRANTS_VERIFIED_EMAIL`](../ENV.md#wardyn_capability_grants_verified_email), on by default),
  - `group` (the login-time union of the ID token's `roles` and `groups` claims, lowercased and deduped — so Entra App Roles are grantable for free),
  - `user_type` (everyone of one user type, named by the type's id),
  - or `all` (every signed-in human).

- A person holds exactly one user type for capability grants, stamped at sign-in,
  - so a `user_type` row is one more subject in the union above:
    - a type **allow** is one more way in, and a type **deny** is a wall no user or group allow lifts for anyone of that type.
- A security admin of that type is bound by it like anyone else; only a super admin is exempt.
- The type must exist when the row is written (`400` otherwise), and a type cannot be deleted while any grant, governance assignment or drive grant names it.
- For the governance ceiling and user drives the type is a **tier**, not a union: `user > group > user_type > all`, so a group assignment overrides the type's profile and the type's profile overrides `all`.
- An API token carries its holder's user type, stamped at mint and re-stamped at the next sign-in, and answers as that type ([API tokens](api-tokens.md)).
- A session whose type was deleted after sign-in is refused (`403`, `user_type_unknown`) wherever a control names a type, never resolved without it.
- Restrictions are the exception: under `WARDYN_IDENTITY_NARROWING=enforce` they combine over every user type a person's sign-in matches ([keeping the strictest floor](governance-writes.md)).

- A `group` subject must be **printable ASCII**, and the write is refused with that reason when it is not — the same rule a console role mapping already gets.
- The snapshot a group grant is matched against carries printable ASCII only.
- So a subject outside that set is a row that can never match anyone: a deny that protects nothing while the Permissions screen renders it as active.
- The check runs on what you typed, *before* lowercasing.
- So a look-alike character that collapses onto one of your ASCII group names (Unicode case folding maps KELVIN SIGN to `k`) is refused rather than quietly stored as the real group.
- The same refusal guards a governance assignment's subject, for the same reason.

- Group membership is a **snapshot taken at login**, carried in the session cookie.
- Grants are read from the database per request, so a new grant takes effect on the very next request but a *directory* change does not until the human signs in again.
- The snapshot is capped at 2048 payload bytes (`maxSessionGroupsBytes`, [`internal/auth/oidc/derive.go`](../../internal/auth/oidc/derive.go)) so the signed cookie stays under the ~4096 bytes a browser silently drops entirely.
- Groups are sorted and dropped **from the end**, so the same human loses the same groups every login instead of a coin flip.
- That is roughly 100 typical group names — past that, grant the user directly, or prefer Entra App Roles on the much smaller `roles` claim.
- `groups_snapshot_stale` on `GET /me/capabilities` reports the "can't tell yet" state distinctly from "holds no groups", because the two must not read the same — but it is never a *pre-upgrade cookie* that produces it.
- The session payload carries a codec version and `decodeSession` requires an exact match (`SessionCodecVersion`, [`internal/auth/oidc/session_codec.go`](../../internal/auth/oidc/session_codec.go)),
  - so a cookie minted before 0.7 — which has no `v` key at all — is not a stale-groups session;
  - it is not a session, and the human is bounced to sign in.
- See [Upgrades](../OPERATIONS.md#upgrades).

- **A DENY is never allowed to evaporate with the snapshot.**
- A group that fell off the 2048-byte cut — or one your directory names with a character the snapshot cannot carry, or a pre-0.7 API token whose completeness was never recorded —
  - has none of its group rows in the scan.
- For an ALLOW that costs the caller access, which is the safe direction.
- For a DENY it would hand back exactly what the row forbade,
  - so the resolver (`capScan`, [`internal/api/capabilities.go`](../../internal/api/capabilities.go)) checks whether **any** group-subject deny row of that kind could cover the value, and refuses when one could —
  - the same scoping the ceiling refusal gets: a deployment with no group deny rows behaves byte-for-byte as it did before.
- The refusal reads as an ordinary capability denial, with a server log line naming the unanswerable snapshot; signing in again (or re-minting the token) resolves it for good.
- Where a deny has to bite with no store read at all, write it against the **user** (either identity).

- **Re-mint pre-0.7 API tokens.**
- A token minted before 0.7 recorded nothing about whether its group snapshot was complete, and that unknown is read as "incomplete" — the fail-closed choice.
- So every request such a token makes takes the extra check above, on every capability it touches, for the whole life of the token.
- It is correct but it is not free, and it is the one lasting cost of the upgrade:
  - re-minting moves those callers (CI jobs, scripts, the headless `wardyn run` lane) back onto the ordinary indexed path and removes the standing possibility of a group-completeness refusal they cannot themselves resolve.
- `GET /api/v1/tokens` lists the deployment's tokens with their `last_used_at`, so the dead ones can be revoked rather than re-minted.

- **A third cause of a partial snapshot: the IdP's own overage.**
- Entra ID stops sending the `groups` (or `roles`) claim altogether once a human is in more groups than the token limit —
  - **200** for a JWT, 150 for SAML —
- and sends a `_claim_names` / `_claim_sources` pointer to Microsoft Graph in its place.
- Wardyn does not dereference that pointer.
- It marks the snapshot **truncated** (`sessionGroups`, [`internal/auth/oidc/derive.go`](../../internal/auth/oidc/derive.go)), which reads downstream exactly like a group that fell off the byte cap:
  - the ceiling resolver treats it as unanswerable rather than as "asked, there were none".
- Without that, such a login would arrive complete-and-empty and quietly shed every group-tier grant and governance assignment.
- Where members legitimately sit in that many groups, the answers that do not depend on the size of the claim are Entra App Roles (the much smaller `roles` claim) and user-subject grants.

- **Every workaround that merely SHRINKS the group claim trades a detected failure for an undetected one.**
- An overage is loud: the claim is absent, the snapshot is marked truncated, and the resolver refuses rather than guessing.
- A FILTERED claim is silent.
- Set `groupMembershipClaims: "ApplicationGroup"` — the "Groups assigned to the application" option, which Microsoft recommends for exactly this limit — and the token carries a smaller list that is *complete by the IdP's account*:
  - no `_claim_names`, no truncation bit, nothing downstream to refuse.
- A governance assignment or a group DENY row keyed on a group that is no longer emitted simply stops applying.
- That is the evaporation the truncation bit exists to prevent, with the detector switched off, and **Wardyn cannot tell the two claims apart**.
- A filtered claim and a full one are identical in the token.

- What that option drops is **nested membership**: "nested groups are not included and the user must be a direct member of the group assigned to the application" ([Configure group claims for applications](https://learn.microsoft.com/en-us/entra/identity/hybrid/connect/how-to-connect-fed-group-claims)).
- The same rule governs group-based **App Role** assignment.
- Nested group memberships are not supported for group-based assignment to an application, so a role assigned to a group reaches its direct members only ([Manage users and groups assignment](https://learn.microsoft.com/en-us/entra/identity/enterprise-apps/assign-user-or-group-access-portal)).
- App Roles are a smaller claim, not automatically a safer one.

<a id="re-key-before-changing-the-claim"></a>

- **So re-key before you change the claim, not after:**

1. List what resolves by group today: `GET /permissions` for every `subject_type=group` grant — **deny rows first**, since those are the ones whose loss WIDENS somebody — and `GET /governance` for every group-tier assignment.
2. Re-point each one at something the new claim will still carry:
   - a group the member is a **direct** member of and that is assigned to the application, or the member themselves (`subject_type=user`, or a user-tier assignment).
3. Then change the claim configuration.
4. Verify with a real login, not by reading the IdP's UI: have an affected member sign in again and read `GET /me/capabilities`, whose `session_groups` is the snapshot their token actually produced. Every group your re-keyed rows name must appear in it. `POST /governance/check` with that exact list says which profile now resolves for them.

- If the groups cannot be flattened and the rows cannot be re-keyed, user subjects are the only shape in this release that a claim-configuration change cannot break without telling you ([`threatmodel/THREAT-MODEL.md`](../../threatmodel/THREAT-MODEL.md) §5).

- An overage also blocks one **role derivation** it must not be allowed to decide.
- The role map is keyed on the very claims the IdP withheld, so an overage login matches nothing — and "nothing matched" is then an absence of evidence, not a fact.
- Falling through to `WARDYN_OIDC_DEFAULT_ROLE=admin` would hand that human the top tier on the strength of a claim nobody read, promoting exactly the member the hidden claim was going to wall.
- Such a login is **denied** (`auth_error=claims_overage`), with a server log line naming the claim and the var.
- The check is narrow, so the ordinary posture is untouched:
  - a login whose claims genuinely matched is served as-is (a hidden claim can only ever *narrow* a highest-wins match),
  - and so is a fallthrough to `user`, the narrowest tier there is — a human in 200+ groups still signs in.
- Only a default WIDER than `user` is refused.
- The remedy is the operator's, and retrying will not clear it: carry the tier on Entra App Roles, map the human's email directly, or stop defaulting unmatched humans to `admin`.

- **What a capability deliberately does not reach.**
- `always`-scope decisions stay on the admin-or-`security_admin` gate even for a member granted the host — a grant must never promote a member's decision into durable workspace config.
- `GET /workspaces` is not narrowed: visibility is not capability, the launch gate is what refuses.
- Machine lanes (`/internal/*`, ground-truth ingest, attach tickets) are untouched.
- Watching a background macOS VM run's desktop is not a capability kind: the site switch and the profile's limits decide it ([macOS VMs](macos-vms.md#watching-a-background-runs-desktop)), and the run's owner alone may open it.
- And where the operator ceiling sets `allow_all_egress` the allowlist is not the gate for a public host, so `egress_host` narrowing bounds no public reach there — the operator's own posture, not a switch that failed.
- An `egress_host` grant is never authority for a private address: under that ceiling a member's own exact entry for one is dropped unless the ceiling lists it ([`POLICIES.md`](../POLICIES.md), "It is a name deny").

- **What a person is offered.**
- The per-person lists the console's pickers read hold only what the caller may use, decided by the same resolver the launch doors refuse with: the `harnesses` (`agent`) of `GET /setup/status`,
  - and the Azure DevOps rows of `GET /me/scm-access` and `/setup/status`'s `scm_access` (`workspace_provider`).
- A refused row is dropped whole, so it reads exactly as a resource the deployment does not have.
- If the grant tables cannot be read, those lists come back empty rather than unfiltered.
- Admins are exempt, as at every door; a `security_admin` is bounded like a member.

- **Managing them** (the seven `/permissions` rows are `securityOps` — admin or `security_admin`; the `/access` rows are `operatorOnly`; `GET /me/capabilities` is member-safe):

| Route | Does |
|---|---|
| `GET /permissions` | the whole grant table plus every enforcement switch, one call |
| `POST /permissions/grants` | upsert one grant on its natural key (`201` new, `200` updated). With `keep_deny`, an allow whose key a deny holds is refused `409` `capability_grant_deny_held` instead of replacing it |
| `DELETE /permissions/grants/{id}` | remove one grant |
| `PUT /permissions/enforcement` | replace the whole switch map — an omitted kind means *off* |
| `GET /permissions/availability/{kind}/{value}` | one resource's "Available to": `restricted`, `allowed_by`, the allow rows naming it, and `warnings`, the person rows that match no one or several people |
| `PUT /permissions/availability/{kind}/{value}` | `{"restricted": true}` turns on "Only…" for one resource, `false` turns it back to Everyone |
| `GET /permissions/explain?subject_type=&subject=&kinds=` | the Explain grid, one named subject's state for every kind; see [`GET /permissions/explain`](#get-permissionsexplain) |
| `GET /access` | the merged role-mapping table (chart + console rows, with collision/shadow provenance) plus the same before/after/changes posture the write guards below evaluate |
| `POST /access/mappings` | upsert one console role mapping on its natural key (`value`) — `201` new, `200` updated; refused on a chart/operator-allowlist collision, an unmatched-outcome flip without `acknowledge_access_change`, or a write that would remove the caller's own admin access |
| `DELETE /access/mappings/{id}` | remove one console role mapping — same flip/lockout guards as the write above |
| `POST /access/preview` | dry-run `roles`/`groups`/email (or the caller's own session) through the SAME derivation a real login would use — no write |
| `GET /me/capabilities` | member-safe: the caller's OWN grants, the switches, their session groups, `groups_snapshot_stale`, and `kinds_version` (a number that goes up whenever the set of capability kinds changes) |

- `PUT /permissions/enforcement` replaces the **whole** map, so an omitted kind is an enforced kind switched off: re-fetch `GET /permissions` immediately before writing, or a stale admin tab can silently disable a control two admins both believe is on.
- `GET /permissions`'s `ETag` header (a content hash of the enforcement map alone, not the grant table) can be sent back as this `PUT`'s `If-Match`: a document that changed underneath a stale tab is refused `412`.
- `If-Match` is optional, and the write is audited either way.

- **"Available to".**
- `workspace`, `image`, `agent`, `workspace_provider`, `model_provider`, `feature`, `policy` and `component` values can each be restricted one at a time (migration `0081_capability_restrictions` began it with the first four).
- **A restricted value is closed whatever its kind's enforcement switch says.** Its kind counts as enforced for that value (`capRead.enforced` is true when the switch is on or the value is restricted), so the "not enforced ⇒ permitted" step never applies to it. An unenforced `feature` kind does not open `service_attach` or `self_host_runner`.
- Only a caller holding an allow row that names the value itself gets it: a `*` allow lists nobody, and a deny still wins.
- `GET /permissions` does not show which values are restricted; [`GET /permissions/explain`](#get-permissionsexplain) does (`restricted: true`), with each subject's resulting state.
- So the "Only…" list is the allow rows for that value, written through `POST /permissions/grants` for a person, a group or a user type.
- Security admins are bound like anyone; only the admin tier is exempt.
- On `image`, the one widening kind, the restriction also switches that one image on for the people listed while the kind stays off for every other image.
- Turning "Only…" on with no allow row naming the value is refused `400`, since the resource would then be available to nobody.
- A policy created with `POST /policies?restricted=true`, or a model provider added with `PUT /model-providers?restricted=true`, is restricted before it is written, so it is never available to everyone, not even for a moment. Until its list is written through `POST /permissions/grants`, only admins may use it. If the restriction cannot be written, nothing is created; if the create fails after it, the restriction is lifted once the resource is confirmed absent. The console does this whenever "Only these" is chosen on a new policy or provider. An organisation `component` always starts restricted.
- A person (`user`) row matches a sign-in id or email, never a display name. With OIDC sign-in, `warnings` names (`grant_id`, `subject`) each person row that misfits People: `unknown_person` (no current People record matches; an existing session may still use the address), `unverified_email` (an email sign-in does not vouch for, so it grants nothing), `email_unconfirmed` (a directory address, such as a SCIM or pre-created one, that Wardyn's records cannot confirm a sign-in uses) or `several_people` (more than one current People record matches). Rows are never rewritten. The console's User adder saves the person picked from People by sign-in id, or the typed text as is, and sends `keep_deny`.
- `egress_host` and `secret` values can't be restricted (`400`).
- The value is the rest of the path, so an image ref's slashes need no escaping.

- Writes are audited as `capability.grant.create` / `.updated` / `.deleted`, `capability.enforcement.write` and `capability.availability.write`.
- Enforcement lives in its own table rather than in SiteConfig because `PUT /site-config` is a full replace: a stale client round-tripping an older document could otherwise silently disable an authorization control.
- There is **no cache** — resolution is two indexed reads per check, so a grant applies immediately; a stale permission cache is a security bug, not a slow page.

### `workspace_provider`

- which git provider row the repositories a member brings in may come from — the row `admitRepoURL` resolves a derived clone URL to ([`internal/api/workspace_providers.go`](../../internal/api/workspace_providers.go)).
- **Six doors**, every one a member can reach: `POST /runs` over the resolved spec's repos and over the legacy `repo` field, and `POST`/`PUT /workspaces`, `POST /workspaces/{id}/scan` and `.../build` — the last three re-point or perform a SERVER-SIDE clone.
- It bounds the PROVIDER, not the repository: admission is URL-prefix matching, not a repo ACL.
- Inert on a deployment with no provider rows,
  - and on a repository whose host no row CLAIMS
    - (a row that claims the host and refuses anyway — disabled, or a base path that did not match — still keys the check)

### `model_provider`

- which model provider (Settings → Model providers, `SiteConfig.ModelProviders`) a person's run may use —
  - the one the request names (`model_provider`, `wardyn run --model-provider`),
  - the one a workspace pins (`llm_cred.provider_ref`),
  - or the agent's default reaching them (`enforceRunModelProvider`, [`internal/api/run_model_provider.go`](../../internal/api/run_model_provider.go); create and Review alike).
- **A workspace pin is gated too**: every model credential is the person's own, so a pin naming a provider they aren't granted refuses the run rather than being exempt.
- Such a person never sees that pin's id: a workspace read (`GET /workspaces`, `GET /workspaces/{id}`, the update response) answers `llm_cred: {"provider_unavailable": true}` in its place, and the launch refusal names no provider.
- Inert with no model-provider block

### `feature`

- whether a member may add an SSH key (`POST /me/ssh-keys`), mint an API token (`POST /me/tokens`) or define a custom component of their own at all
- One check at each mint door (the token door keeps its user-view `409`; the SSH door stores a capped key).
- `ssh_key` also gates the SSH ticket mint (`POST /runs/{id}/attach/ticket` with an `ssh-*` purpose, target `runs.ssh_ticket`) while `WARDYN_SSH_TICKETS` is on; an `attach-forward` ticket is not asked. A connection already open is not closed by a later deny.
- Mint only: a key or token that already exists keeps working until it is removed or revoked.
- `custom_component` gates saving a component (`POST`/`PUT /me/components`) and attaching one the person defined, inline or saved, to a run (`componentAttachRefusal`, [`internal/api/components_authz.go`](../../internal/api/components_authz.go)).
  - It is on for everyone from the release that adds it, until a deny row names it. This is the one value that sets aside "an upgrade with no configuration changes nothing".
  - Where `feature` is already enforced, it is off for anyone no allow row (the value or `*`) covers, so write that row before upgrading.
  - A refusal carries the reason `capability_feature` with the target `runs.component`.
  - See [Custom components](custom-components.md#custom-components).
- `service_attach` gates a service identity's sponsor entering one of its runs (a terminal or a UI app); see [`service_attach`](#service_attach).
- `self_host_runner` gates a person minting a registration token for a runner of their own; see [`self_host_runner`](#self_host_runner).
- `inbound` gates declaring a UI app that named callers can reach through the gateway; see [`inbound`](#inbound).
- `gpu` gates asking for a GPU in a run; see [`gpu`](#gpu).
- Any other value is refused at write time (`400`), except an allow of a lowercase snake_case name: it is stored inert and grants nothing until a release ships that feature, so it can be staged before upgrading.

#### `service_attach`

- Off for everyone: migration `0167_service_attach_restriction` restricts the value, so a `*` allow grants nobody.
- An allow row that names `service_attach` admits its subject; one written for subject `all` admits every sponsor.
- A deny, a user-type deny included, wins; a super admin sponsor needs the grant too.
- Asked at the attach-ticket mint only: a withdrawn grant refuses the next ticket and ends no session already open. The sponsorship itself is asked again while a terminal is open: a terminal ends at its next check once the person is no longer the identity's sponsor.
- A portal's delegated token gets no sponsor reach.

#### `self_host_runner`

- Off for everyone: migration `0178_self_host_runner_restriction` restricts the value, so a `*` allow grants nobody.
  - An allow that names it admits its subject; one for subject `all` admits everyone, and is the way to keep the 0.9.0 behaviour.
  - An estate upgrading from before 0.9.1 with a claimed runner keeps self-hosting open, whoever minted the runner's token: the migration adds that `all` allow. A deny still wins, a `*` feature deny included.
  - An estate with no claimed runner starts closed; add the grant after upgrading. So does a database that took 0.9.1's migration while it counted only runners their owners minted: the migration does not run again.
  - The grant for everyone is `POST /api/v1/permissions/grants` with `{"subject_type": "all", "capability": "feature", "value": "self_host_runner", "effect": "allow"}`. Name a `user`, `group` or `user_type` subject instead to open it to fewer people.
  - While the value is restricted, runners people own are claimed and no grant row names the value, setup status shows a "Self-hosted runner tokens" warning for admins with that body. A deny row naming the value also clears it: that is a choice to keep it closed.
- Asked at `POST /me/runners/tokens` only (reason `capability_feature`, target `me.runners.tokens`). Existing runners, claims and the admin mint are never asked.
- Admins are never asked, even with `WARDYN_GOVERN_ADMIN_RUNS` on: the admin mint lets them name themself.

#### `inbound`

- Off for everyone: migration `0239_inbound` restricts the value, so a `*` allow grants nobody.
  - An allow that names `inbound` admits its subject: a person, a group, a user type, a service identity (a `user` grant naming `service:<name>`), or `all`.
  - A deny wins.
- Asked when a **request** declares an inbound app (`ui_apps[].inbound`), in its `inline_policy` or the keys of its `policy_overlay`.
  - The doors are `POST /runs`, preflight and the policy preview, and they answer alike. A refusal is `capability_feature` with the target `runs.ui_apps`.
  - A stored policy's or a ceiling's inbound apps are the administrator's choice, so a run that only inherits them is not asked.
  - Operators are never asked.
- A withdrawn grant refuses new runs and ends none already going.
- It gates the declaration only. Calling an inbound app needs no grant: the callers a run names are the allow-list, and a profile's `deny_ui_apps` or `deny_interactive` removes the apps ([UI sandboxes](../UI-SANDBOXES.md#inbound-let-named-callers-reach-a-port)).
- Minting the inbound token a caller uses is the `api_token` door above, not this value.

#### `gpu`

- Off for everyone: migration `0440_run_gpu` restricts the value, so a `*` allow grants nobody.
  - An allow that names `gpu` admits its subject. The grant for everyone is `POST /api/v1/permissions/grants` with `{"subject_type": "all", "capability": "feature", "value": "gpu", "effect": "allow"}`.
  - A deny wins.
- Asked when a request carries `gpu` (`nvidia` or `render`): at `POST /runs`, preflight and the policy preview. A refusal is `capability_feature` with the target `runs.gpu`.
- Admins are not asked.
- The grant is asked when the run starts. A later deny stops new GPU runs; end a running one to take its GPU away.
  - A proxy-only revive, which is allowed, restores a run's network without asking again.
- The grant is one of several conditions: the run must also land on a remote-hosted runner that offers the GPU ([`WARDYN_DOCKER_GPU`](../ENV.md#wardyn_docker_gpu)).

### `GET /permissions/explain`

- the Explain grid: for one named `user`, `group` or `user_type` subject, every kind's state —
  - `everyone`,
  - `this_type` (an allow, including one written for `all`),
  - `blocked` (a deny that covers the value),
  - `admins_only` (the widening `image` kind, off or with no allow),
  - or `not_available` (an enforced narrowing kind with no allow, or a restricted value no allow naming it lists this subject)
- at the `*` default plus every specific value a grant names or "Available to" restricts (`restricted: true`).
- Each cell is the resolver's own answer, switch and restriction included, for a person who is exactly that subject:
  - only rows naming that subject or `all` are read,
  - so a user's group and type rows are not included.
- The subject is folded the way a grant's subject is, and a user type that doesn't exist is refused (`400`); `kinds` defaults to every kind
