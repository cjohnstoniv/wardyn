> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Governance writes, and the second human

The optional switches that hold a write until a second human decides it, and the walkthrough
an operator follows to turn one on and run the queue.

[Delegation](delegation.md) says, for each kind of consent, who may give it and when a second person is needed.

**Optional: require a SECOND human on egress decisions.**

- Set `WARDYN_EGRESS_SECOND_HUMAN=1` and the human who DECIDES an `egress_domain` approval may not be the human who created the run.
- Off by default, because it would deadlock every single-operator deployment.
- A self-*deny* is refused too. A refusal is a `403` recorded as `authz.denied` with `reason: second_human_required`, landing **before** the decision is written, so a refused decision leaves the approval `PENDING`.
- Scoped to `egress_domain` only; `credential` and every other `tool_call` approval are admin-only, and the two a run's owner may decide, an Azure DevOps access request and one MCP call, have their own switch, `WARDYN_CAPABILITY_SECOND_HUMAN`.
- The rule cannot apply to a run with an empty `created_by` (a system-created follow-on run): it has no human creator.
- **Local mode REFUSES the switch** (`503`): it authenticates nobody, so the decider and the run's `created_by` both come from the client-supplied, DEV-ONLY `X-Wardyn-Principal` header, and no request can prove a second human decided.
- Configure SSO to use this switch, or leave it unset. The refusal covers only `egress_domain` decisions.

**Optional: the same for Azure DevOps capability escalations.**

- A member may decide an Azure DevOps capability escalation on a run they own; ownership is the whole member rule, so a creator can approve their own, admin-class capabilities included.
- Set `WARDYN_CAPABILITY_SECOND_HUMAN=1` and the human who creates the run can neither approve nor deny its Azure DevOps escalation or MCP call approval; a different administrator decides.
- It is a separate switch, off by default, with every rule above:
  - the same `403` / `second_human_required`, the approval left `PENDING`, the `503` in local mode (plus a boot warning), and the `admin-token` break-glass, whose `approval.second_human.bypass` row names this switch in its `switch` field.
- Each switch governs only its own kind.
- A run's attention state follows the setting, as for egress: it stops naming the creator as the one who can act.

**Units and memberships.**

- Units form a tree under one Default unit, whose walls are the deployment default: a unit built on the deployment default is its child; a standalone unit is top-level.
- Memberships are keyed by unit, subject type and subject, so a person can belong to several units.
  - Re-posting `POST /governance/memberships` for the same unit and subject updates `priority` and `home`, and never moves the subject to another unit.
  - `home: true` marks the unit a person runs in when a run names none.
  - With a stale group list, a run naming no unit is refused `groups_snapshot_stale` while any group home exists, unless the person's user membership is their home.
  - A held membership change's `target_key` is `<unit_id>:<subject_type>:<subject>`; one held before the upgrade reads `stale` at approval: propose it again.
- A unit with `mode` `pass_through` has its parent's walls exactly: it sends no `overlay` or `overlay_limits` and names its parent in `parent_id` (`400` `governance_unit_request_invalid` otherwise).
- A unit path is at most `governance_max_depth` deep (site config; 16 unset, max 64; `0` resets, `null` keeps it); Default or a top-level unit is 1.
  - A write past it: `409` `governance_unit_depth`.
  - Lowering it below the deepest path: `400` `site_config_invalid`, naming that path.
- Unit admins govern their units and the units below them; [unit admins](unit-admins.md) has the full rule.
  - A security admin's unit-admin grant follows `WARDYN_GOVERNANCE_SECOND_HUMAN`, so a single-admin install can create unit admins.
  - A unit admin's widening, a grant of a unit admin below included, is always held, whatever the switch says. A held change to a unit itself is decided by a security admin or an admin of a unit above it ([unit admins](unit-admins.md#four-eyes)).
- `GET /governance` gives units `kind` (`default` for Default), `mode` and `depth`, memberships `home` and `legacy` (only a person's first by precedence is a context), and `max_depth`. `ApplyGovernance` and `PlanGovernance` match memberships by unit name and never write Default or `legacy`.
- A revive, admin restart, resume or run-end extension (`run.end.set`, a service's lease renewal included) is refused `409` `unit_membership_gone`, and a move to another runner `403` `move_destination_refused` (layer `governance_unit`), once the owner holds no membership of the run's unit or one above it. The owner's own checks their memberships (the `run.revive` row's `arm` `owner_session`). Anyone else's passes while such a unit has a membership the owner could hold: their sub, user type, `all` or any group, never an email row (`arm` `row_can_match`). Only the `run.revive` denied row carries `arm`; the `run.end.set` and `run.resume` denied rows carry `subject` and the reason. For a run with a strict workspace or an organisation component with a unit pin, only a membership in that resource's unit or a unit under it counts, as at launch. A recorded workspace that has been deleted refuses the run (on the `run.revive` row, `arm` `workspace_gone`), and so does a deleted organisation component (`component_gone`). A run an issuer portal started for its own person also passes while that portal is registered and its pin covers the run's unit, unless the run carries a strict workspace or an organisation component with a unit pin, or one that has since been deleted ([where a portal's person runs](api-tokens.md#where-a-portals-person-runs)).
- The Default unit is read-only (`PUT` and `DELETE` are `409` `governance_unit_default_readonly`; its walls are `WARDYN_DEFAULT_POLICY`) and memberless: adding or moving a membership into it is `409` `governance_membership_default_unit`.
- A `PUT /governance/units/{id}` replaces the unit's ceiling and limits. To avoid putting back what someone else saved since your read, send the unit's `updated_at` from that read as `expected_updated_at`. If the unit was saved or deleted after it, nothing is written and the answer is `409` `governance_unit_stale`: read the unit again and redo the edit. A deleted unit is not created again at its id, even where `PUT` may create one. The console's assistant drafts always send it. A body without `expected_updated_at` is written as before, whatever was saved since, so older clients and scripts keep working unchanged.
- `PUT /governance/memberships/{id}` `{"unit_id"}` moves a membership, keeping its id, `priority`, `home` and `legacy` (audit `governance.membership.write`, with `from_unit_id`). An unknown unit is `404` `governance_unit_not_found`; one the subject is in, `409` `governance_membership_invalid`.
- `POST /governance/memberships/{id}/promote` makes a legacy membership a context (already one: `409` `governance_membership_invalid`); audit `governance.membership.promote`. Both follow the switch below, held as ops `move`/`promote`.
- Deleting a legacy membership can let a lower legacy one become someone's context. `activates: [{unit_id, unit_name}]` lists those units in the held change's diff, or the direct delete's `governance.membership.delete` row.

**Restrictions.**

- A restriction (`/governance/restrictions`) is a list of narrowing rules (with `withheld_grants`, credentials kept from the run) that follows its members; a workspace's unit pin is `PUT /workspaces/{id}/owning-unit` (`strict: true` drops the parent-unit mapping: only people whose own unit is the pin or below it run on the workspace), and an organisation component's is `PUT /components/{id}/owning-unit`.
- A restriction can carry `denied_domains`, `allowed_domains`, `allow_all_egress: false`, first-use approval, `max_holds`, a confinement floor, `auto_stop_after_sec`, `git_push_any_branch: false`, `push_rules`, `desktop`, `recording` (a floor), `data_out`, `tool_rules`, `withheld_grants`, and `azure_devops_capabilities` / `github_capabilities`, capability caps that follow its members, and in its limits the `deny_*` switches, `allowed_models` and the caps. Each only narrows, by the same rule a unit's walls use, in every unit its people run in.
- A restriction that names `allowed_domains` and not `allow_all_egress` turns open egress off for its people.
- A restriction's first `allowed_domains` naming a host or wildcard waits for a second person, on create and on update, though it closes open egress: an exact entry grants what open egress does not, such as credential injection.
- A restriction binds a run that is already running: a revive meets it again, a credential for a host outside its `allowed_domains` is withheld at the next mint, and an approval cannot admit such a host. That holds for a restriction the run started under. One a person gains later applies when the next start or revive resolves it. A new group restriction, or one on a user type other than the stamped one, needs the owner's own sign-in: an admin's revive finds user, everyone and stamped-type restrictions and keeps the captured ones. Any other restriction comes back only through the captured ids. The owner's own revive is held to the same rule as a new run: with `WARDYN_IDENTITY_NARROWING=enforce` and a restriction on another user type, a stale or truncated group snapshot refuses the revive until they sign in again; under `audit` it is recorded in `governance.restriction.alert`. A failed read of the owner's identity, or a user type deleted since they signed in, refuses the revive in either mode.
- Keeping the strictest floor:
  - Key a floor restriction on a group, not a user type. Restrictions on groups combine over every group a person holds, so a person in both a restrictive and a permissive group keeps the restrictive floor.
  - A person's sign-in can match several user types. Their session is stamped with the highest-priority one, and two types tied at the top refuse sign-in.
  - With `WARDYN_IDENTITY_NARROWING=enforce` (the default), restrictions keyed on every type the sign-in matches apply, as group restrictions combine. Under `audit` only the stamped type's apply, and the ones the others would add are recorded in `governance.restriction.alert`, at most once a day per person and set.
  - The match reads the person's email and session groups, which hold the identity provider's roles claim too unless the snapshot is truncated. Without single sign-on, and for a service identity or a portal person, whose type is their row's, only the stamped type's apply.
  - Under `enforce`, while any restriction names a type other than the stamped one, an unusable group snapshot is refused: a stale or truncated snapshot, or a token from before snapshots.

**Optional: four-eyes on governance writes.**

- Set `WARDYN_GOVERNANCE_SECOND_HUMAN=1` and no single administrator can change a governance profile, an assignment, a capability grant, the enforcement map, a value's availability, a user type's priority, a role mapping or a key-domain assignment alone.
- With it on, a human's write to `POST/PUT/DELETE /governance/units`, `POST/PUT/DELETE /governance/memberships` (with `POST /governance/memberships/{id}/promote`), `POST/DELETE /permissions/grants`, `PUT /permissions/enforcement`, `PUT /permissions/availability/{kind}/*`, `PUT /user-types/{id}` (when the priority changes), `POST/DELETE /access/mappings` or `PUT/DELETE /key-domains/assignments/{subject_type}/{subject}` is decoded and validated exactly as before and then stored as a pending change, answered `202` with `Location: /api/v1/governance/changes/{id}` and `{"pending_change": {id, target_kind, op, target_key, state, proposed_by, proposed_at, expires_at, diff}}`.
- Nothing is applied. `diff` is rendered by the server, never by a client:
  - the target's current row and the proposed one (every ceiling passes the same read-redaction as a read of it) plus the changed field paths;
  - for an assignment, `diff.after` embeds the profile it points at as it stood at the proposal.
- A second human approves it with `POST /governance/changes/{id}/approve`, or any authorised human rejects it with `POST /governance/changes/{id}/reject` (an optional `reason`, at most 512 characters, no control characters, recorded on the change and its audit row only).
- `GET /governance/changes` lists the queue (`?state=` narrows it; pending by default), `GET /governance/changes/{id}` reads one, and `GET /governance/changes/{id}/impact` replays a pending one through the dry run: the assignments whose walls change (each a person, a group or Everyone) and the live runs it reaches, or `not_computed` with `kind` (also a membership added, removed or promoted, or a unit deleted), `stale` or `refused`.
- `diff.review` says why a change was held: `verdict` is `widens`, `narrows_held` or `not_checked`; `widens` names each field that widens and its entries; `held_because` names why a change that widens nothing is held; `risk` grades a profile or move before and after. A request has none.
- A save made from an assistant draft carries a mark that is informational: a marked save gets the verdict, risk, holds and approvals of the same save unmarked. The server checks it against the person's own session, from the `X-Wardyn-Assistant-Session` header or its own match of a session live or ended less than two hours ago. The two-hour window applies only when the server finds the session itself: a header naming the person's own session on the same target is honoured at any age.
  - A held unit save stores it as `drafted_with_session`. A unit save applied directly (switch off, an exempt write, or a unit admin's new unit) makes no change record, so only its `governance.unit.write` row is marked.
  - Saving a new unit is marked from the person's own assistant session for a new unit, never from a session on an existing unit or another person's session. Saving changes to an existing unit is marked only from a session for that unit.
- `GET /governance/changes?approver=security` lists only the changes a security admin alone may decide: no unit admin governs every unit they touch.
- The proposer may write why the change is wanted, and a ticket reference, with `PUT /governance/changes/{id}/note` (`{"reason","ticket"}`, both optional).
  - Only the proposer may, and only while the change is pending. A second write replaces the first.
  - The reason is at most 500 characters. The ticket is one line of at most 128. Neither holds a control character.
  - Both are free text, never checked against a ticketing system. A change read shows them as `note: {reason, ticket}`, and the audit row `governance.change.note` records them.
  - `wardyn governance set --reason ... --ticket ...` writes them on every change the apply held.
- A change nobody decides expires after `WARDYN_GOVERNANCE_CHANGE_TTL` (default `72h`).
- Wardyn sends no message when a change waits. The acknowledged audit webhook ([ENV.md](../ENV.md#acknowledged-delivery-delivery-acknowledged)) carries every audit row, so a relay you run can notify the people who decide:
  1. Keep the rows whose `action` is `governance.change.propose` or `governance.change.note`.
  2. Route on `data.units`, the ids of the units the change touches. A row with no `units` is for security admins.
  3. Fetch `GET /governance/changes/{id}` (the row's `target`) for the diff and the note.
  4. Deduplicate on the row `id`: delivery is at-least-once.

- **Who may approve.**
  - The approver must pass the predicate of the tier the write was proposed on, never a weaker one.
  - Profile, assignment, grant, enforcement, availability and user-type priority changes are proposed on the security tier, so a security admin or a super admin approves; a security admin may approve a super admin's change.
  - A role mapping, an organization pool's remote-hosted runner add or removal and organization runner removal that the table below marks, and a profile change that sets a mount's host path or makes a mount writable, is written on the super-admin tier, so only a super admin approves one:
    - a security admin who tries is refused `403` `authz.denied` reason `admin_surface` (target `governance.change`),
    - and those changes are neither listed to a security admin nor readable by one (`GET /governance/changes/{id}` answers `404`).
  - The predicate is evaluated again inside the approval transaction: a token revoked since it authenticated, cut off by a session revocation, or whose role no longer passes is refused, and so is a browser session signed out, revoked or turned off since it authenticated, with the answer its next request would get; the change stays pending.
- **Distinct human.**
  - An approval is refused (`403`, `authz.denied`, reason `second_human_required`, target `governance.change`) when the approver's principal equals the proposer's, or when both emails are non-empty and equal once case-folded.
  - The proposer may reject their own change, even when they could not approve it. That withdraws it, and the reject row carries `withdrawn: true`.
- **What applies.**
  - One transaction locks the change, requires it pending and unexpired, compares the target (and, for an assignment, the profile it points at) and the deployment default with what the proposal reviewed, applies the write and moves the change to `applied`.
  - A write to the target in between (the break-glass included), a rename or ceiling change of the profile an assignment points at, or a changed deployment default makes the change `stale` (`409` `governance_change_stale`): it never overwrites.
  - The write is re-validated against the current deployment default, so an approval cannot apply what a direct write would refuse.
  - Two approvals racing on one change apply it once; the other is `409` `governance_change_not_pending`.
  - A failure after the write rolls it back.
- **Exemptions.** Which writes apply directly, and what stays held, is in step 2 of the [walkthrough](#four-eyes-on-governance-writes-a-walkthrough).
- **Per target.**
  - *Capability grant* (`POST`/`DELETE /permissions/grants`): the target is the grant's natural key (subject type, subject, capability, value);
    - a delete by id is resolved to it at proposal, so a pending delete and a pending upsert of one grant collide.
    - Staleness covers the row at that key.
  - *Enforcement* (`PUT /permissions/enforcement`): the whole-map replacement.
    - A stale `If-Match` is refused `412` at proposal as for a direct write; the approval then compares the map's ETag and is serialized by its transaction, not the in-process lock a direct write takes.
  - *Availability* (`PUT /permissions/availability/{kind}/*`): held whenever the stored restricted bit changes, in either direction.
    - Staleness covers the bit and the allow rows naming the value, so a restriction accepted at proposal is applied only while its list is what it was.
    - A create that restricts its own new value is written directly, never held: an organisation component's create, and `POST /policies` or `PUT /model-providers` with `restricted=true`. Nobody could use the value before, so it narrows nothing.
  - *User-type priority* (`PUT /user-types/{id}`): held when the priority changes, whole (a name and a priority edit together are one held change).
    - A name or description edit alone applies directly.
  - *Role mapping* (`POST`/`DELETE /access/mappings`): the posture-flip acknowledgement is judged at proposal and carried in the payload with the before and after it acknowledged, and judged again when the change is applied.
    - If applying it would now do something else to unmatched people, the acknowledged effect is stale and the approval is `409` `governance_change_stale`.
    - The lockout guard runs when the change is applied, against the claim snapshot of the **approver**;
      - the proposer's own facts are not consulted (they may have been demoted since, and the second human is the safeguard against them).
    - The `admin-token` is exempt from the guard as it is on a direct write.
    - The tokens a demotion strands are revoked after the approval commits, as after a direct write.
  - *Service identity* (`POST /service-identities`, `POST /service-identities/{name}/sponsors`, a `DELETE /service-identities/{name}/sponsors/{principal}` on an identity with `sponsor_cap`, and a `PATCH /service-identities/{name}` that changes the sponsor, or sets or changes the prewrapped image prefix): the target is the identity's name.
    - A sponsor-changing PATCH is held whole: its description and suspend parts apply only with the approval.
    - Removing the prefix on its own applies directly; in the same PATCH as a held write it is held with it. A prefix changed after the proposal, by any server, makes it stale.
    - A description or suspend PATCH, a PATCH naming the current sponsor, unsuspend and retire apply directly; the user type never changes on a PATCH.
    - A create applies only while the name is free, the sponsor is bound and active and the type exists; a sponsor change only while the identity is not retired or recreated and its sponsor is the one reviewed.
    - On approval the identity's tokens are revoked as after a direct sponsor change, and `service_identity.create` or `.update` is written.
    - A held PATCH that also suspends, or that changes the sponsor, ends the identity's live runs on approval. When some cannot be ended, the row carries `runs_end_failed` and `runs_left`, and the answer carries `runs_end_failed` and a `detail`; a PATCH with `suspended` true ends them.
- **Audit.**
  - `governance.change.propose`, `.approve`, `.reject`, `.expire` and `.bypass` ([AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md)).
  - On approval the target's own row (`governance.unit.write`, `governance.membership.write`, ...) is written too, its actor the approver, carrying `change_id` and `proposed_by`.
  - The proposer, the approver, their emails and a rejection's `reason` are personal fields: the `audit_personal_fields` erasure scope clears them from the change rows, and a pending change whose proposer is erased expires, so one with no recorded proposer is never approved.
- **Residual risks.**
  - The `admin-token` is single-human by design; local mode authenticates nobody and answers every covered write `503` (step 1 of the [walkthrough](#four-eyes-on-governance-writes-a-walkthrough)).
  - A database writer can change the tables directly. That writes no audit row, so the chain cannot show it; only the database's own audit logging can.
  - Each change is reviewed alone: two separately approved changes can compose into a widening neither diff shows.
- **In the console.**
  - The Governance screen's Changes tab lists pending changes with the server's diff; an approver approves or rejects there (a reason is optional).
  - A held console write shows "Submitted for approval" where it was made, never a save.
  - Approve is disabled on your own proposal; the server remains the authority.

> [!IMPORTANT]
> **The `admin-token` principal BYPASSES it**, and you should plan around that.

- A bare `WARDYN_ADMIN_TOKEN` caller is attributed `system`/`admin-token`: a shared token carries no per-human identity to compare, and `X-Wardyn-Principal` is ignored off local mode so a token bearer cannot forge one.
- Refusing the token would lock you out of your own approval queue when SSO breaks, so the bypass is the deliberate break-glass.
- It is not silent. A governance write or approval by the token is audited as `governance.change.bypass`; an egress, capability, file-download or unit-decider approval by the token is audited as `approval.second_human.bypass` beside the `actor_type=system` `approval.decide`. Alert on `governance.change.bypass` for this gate.
- **For this gate to actually bind, treat the admin token as a break-glass credential** — configure SSO, and hold the token out of band.

## Four-eyes on governance writes: a walkthrough

- The rules are under "Optional: four-eyes on governance writes" above; this is the order to work in.
- The switch and its TTL are in [ENV.md](../ENV.md); the audit rows in [AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md); the residuals in [THREAT-MODEL.md](../../threatmodel/THREAT-MODEL.md) §5 "Four-eyes on governance writes".

**1. Before you turn it on.** All four must hold, or the switch deadlocks you or does not bind:

- **SSO is configured.** Local mode authenticates nobody, so with the switch on every covered write and every approve or reject answers `503` `governance_second_human_local_mode`.
- **The admin token is held out of band.** It applies a covered write directly and approves a change, each audited as `governance.change.bypass`. It is the break-glass and the one way past this gate.
- **Two humans can approve.** Every covered target needs a second security admin or super admin, except role mappings and an organization pool's remote-hosted runner add or removal and organization runner removal, which need a second super admin (see step 6).
- **Every CLI and SDK caller is upgraded.** A client built before 0.8.6 decodes the `202` as an empty object ([sdk.md](../sdk.md) "Old clients"): nothing applies unapproved, but its error confuses.

Then set `WARDYN_GOVERNANCE_SECOND_HUMAN` (and, if `72h` is wrong, `WARDYN_GOVERNANCE_CHANGE_TTL`) in the daemon's environment; on Kubernetes that is the chart's existing `env` map.

- Both are read at boot.
- Turned off later, pending changes stay approvable and rejectable under the same rules, self-approval included; new writes apply directly.

**2. What is held, and who approves it.** A write the table lists is held when the condition in its row is true, and approved at the tier it was proposed on.

| Write | Held when | Approver |
|---|---|---|
| Governance profile create, update, delete | the write is not exempt (see the lists below the table) | security admin or super admin |
| Governance membership upsert, move, promote, delete | always, deletes included | security admin or super admin |
| Capability grant upsert, delete | always | security admin or super admin |
| Enforcement map replace | always | security admin or super admin |
| Availability set | the stored restricted bit changes, in either direction | security admin or super admin |
| User-type priority update | the priority changes | security admin or super admin |
| Role mapping upsert, delete | always | **super admin only** |
| Key-domain assignment set, delete | always | security admin or super admin |
| Service identity create, and a PATCH that changes the sponsor or sets or changes the prewrapped prefix | always (the PATCH whole) | security admin or super admin |
| Inbound federation turned on (`PUT /inbound-federation`), and a trust's create (`POST /inbound-trusts`); turning it off and a trust delete are never held, and turning it off cancels a pending turn-on | always | security admin or super admin, signed in |
| Egress baseline (`PUT /governance/egress-baseline`) | always | security admin or super admin |
| The Wardyn boundary (`PUT /governance/boundary`, see [boundary.md](boundary.md)) | always | security admin or super admin |
| The recording level (`PUT /governance/recording`) | always | security admin or super admin |
| A platform envelope (`PUT` or `DELETE /governance/units/{id}/envelope`) | always | security admin or super admin |
| An agent harness's rules (`PUT` or `DELETE /agent-rules/{harness}`, see [Agent rules](../POLICIES.md#agent-rules)) | always | security admin or super admin |
| A restriction delete or loosening; a unit pin moved off its branch (a workspace's or a component's), or a strict workspace pin made plain | always | security admin or super admin |
| An approval rule (`PUT /governance/approval-rules/{name}`, see [approval-rules.md](approval-rules.md)); a `DELETE` is never held | always, an edit included | security admin or super admin |
| Credential delivery policy (`PUT /governance/credential-delivery`) | always | security admin or super admin |
| Runner pool use policy set, delete | always | security admin or super admin |
| Remote-hosted runner people policy set, delete | always | security admin or super admin |
| Remote-hosted runner added to an organization pool | the runner is in another pool that carries a use policy | **super admin only** |
| Remote-hosted or organization runner removed from an organization pool | the pool carries a use policy | **super admin only** |
| Runner trust class change (`PUT /runners/{id}/trust`) | the class changes | security admin or super admin |
| Run node record (`POST /runs/{id}/node-record`) | the held run shows a reused node name or no causal association, or four-eyes is on | security admin or super admin |
| The assistant's settings (`PUT /assistant/settings`, see [admin-only-writes.md](admin-only-writes.md)) | the change lets the assistant do more, whatever the switch says: a purpose or the run-history switch turned on, a provider marked, a purpose or a model added to a mark, a model list emptied, or a never-sent kind removed. A change that only turns things off applies at once. Saving a model provider with a new address or kind, or removing it, drops its mark; marking it again is held | **super admin only** |

Exempt, so applied directly:

- a profile update whose new effective profile is no more permissive than the current one (the same resolved comparison composition uses, `Leq`) and whose member CPU and memory cap is no higher,
- a rename that changes nothing else,
- an availability `PUT` that leaves the restricted bit as it is,
- and a user type's name or description edit that leaves its priority alone.

Held even when the update narrows:

- a change to the contact,
- a removed lock, or a re-parent that takes the unit out from under a lock its old parents hold,
- a rename of a profile with a group assignment that shares its priority with another profile's group assignment: a person in both groups gets the profile whose name sorts first,
- an added `llm_inspection` naming a `detector_sidecar_url` where the profile had none: the sidecar receives spans of the model traffic of everyone under the profile. An added inspection without one narrows.

Everything else is held, deletes and every assignment write included: deleting an assignment widens its subjects back to the deployment ceiling. No grant, enforcement, availability, priority or role-mapping write has a narrowing exemption, because each can widen:

- deleting a deny grant,
- lifting a restriction (which admits every person with no grant write),
- turning enforcement on,
- raising a priority (which moves a person matching two types onto the other at their next sign-in).

**3. Propose, review, decide.**

- A held write answers `202` with the change.
- Its `diff` is the server's: the current row, the proposed row and the changed field paths.

The proposer, or anyone else, then:

```
wardyn governance set ci-governance.json          # held writes print as pending; exit 0
wardyn governance changes list                    # pending by default; --state applied|rejected|expired|stale
wardyn governance changes approve <change-id>     # a different human, at the right tier
wardyn governance changes reject <change-id> --reason "widens egress past the review"
wardyn governance changes show <change-id> --impact          # who and what approving it would reach
wardyn governance changes approve <change-id> --reason "..."  # an approval with the approver's reason
wardyn governance changes take-back <change-id>               # withdraw your own approval while it waits
wardyn governance approvals-needed get                        # how many approvals each kind needs
wardyn governance approvals-needed set --file counts.json     # held for the highest count in force
```

- `governance set` exits 0 on a pending result and skips `--prune` until every write is decided: run it again then.
- `wardyn governance plan` previews the same apply without writing. Read its `deletes:` list, every item a prune would remove, before `set --prune`:

```
wardyn governance plan governance.json --prune   # plan: N create, N update, N delete; then the deletes
wardyn governance set governance.json --prune    # the same apply, once the plan is what you expect
```
- Running the SAME document again before then is safe: a target whose held change is that very write reports pending, naming it, and the rest of the file applies.
- A document edited since is refused at that target (`409` `governance_change_pending`, naming the held change) until it is decided; none of the edit is stored.
- The console does the same on the Governance screen's Changes tab, with the diff in a drawer; Approve is disabled on your own proposal.
- There is at most one pending change per target:
  - a second proposal at the same target is `409` `governance_change_pending`, which names the first and carries it in `pending_change`,
  - with `pending_change_matches` saying whether it is the very write that was refused (same operation, same payload).
- A new profile's target is its name while its create waits, so creating that name again (`POST`, or `PUT` at any new id) meets the held create.

**4. Expiry and stale changes.**

- A change undecided within the TTL is `expired` and cannot be approved (`409` `governance_change_not_pending`); propose it again.
- A change is `stale` (`409` `governance_change_stale`) when, at approval, the target, the profile an assignment points at or the deployment default differs from what the proposer's diff showed.
- Approval never overwrites: propose a stale change again. The usual cause is a direct write in between, the break-glass included.

**5. Reading the audit.**

- Filter `GET /audit` by `action_prefix=governance.change.`.
- A normal change is a `governance.change.propose` row (actor the proposer, `Target` the change id) followed by a `governance.change.approve` row and, beside it, the target's own row (`governance.unit.write`, `capability.grant.create`, `access.role_mapping.write`, ...).
- That row's actor is the approver and it carries `change_id` and `proposed_by`: two named humans for one change.
- Also look for:
  - `governance.change.bypass`: the admin token wrote or approved. Alert on it.
  - `governance.change.approve` with outcome `failure`: not applied (`error` is `stale`, `not_pending`, `refused` (unit removed) or `error`).
  - `authz.denied` with reason `second_human_required` or `admin_surface` and target `governance.change`: a self-approval, or a security admin at a role-mapping change.
  - A target row with **no** `propose`/`approve` pair beside it, switch on: a write that was not held (step 2's exempt writes, a unit admin's new unit, step 7), or the admin token's, with `governance.change.bypass` beside it. A direct database change writes no row at all: see the threat model's "database is not four-eyed" residual.

**6. One super admin.**

- Role mappings, a held remote-hosted runner add to an organization pool, and a held remote-hosted or organization runner removal from one, are written on the super-admin tier, so only a super admin may approve one, and nobody approves their own.
- With a single super admin, no role mapping or held pool membership can change while the switch is on, except through the admin token (audited as a bypass).
- The lockout guard is judged against the **approver's** own roles at apply, so the approver cannot be the person whose mapping change would strip their own admin.

**7. What stays single-human.**

- Workspace approved and denied egress lists, record-egress promotion, `/policies`, `/site-config`, `/integrations`, the approval `always` scope, user-type create and delete, and the SCIM purge's deletion of a person's own assignments and grants.
- Organisation-scope wall presets are also written by one admin, directly and with no hold. A preset only narrows, so this widens nothing.

**8. Credential delivery rows a release cannot build.**

- A stored `PUT /governance/credential-delivery` row that names a mode the server cannot build for its class stays stored, and a run that needs it is refused.
- `GET /governance/credential-delivery` lists these rows as `unbuildable`.
- Setup status shows a `credential_delivery` warning, for operators only. It changes nothing and never blocks.
- The Runner credentials page does not list the rows. Read `unbuildable` from the `GET`, then set each row to a buildable mode or to refuse.

## Several approvers: `WARDYN_GOVERNANCE_MIN_APPROVALS`

- `WARDYN_GOVERNANCE_MIN_APPROVALS` (1 to 9) is how many distinct people must approve a held change. It is independent of `WARDYN_GOVERNANCE_SECOND_HUMAN`: the switch decides what is held, and the minimum how many approve whatever is held.
- Unset, approvals work exactly as before. Unsetting it never lowers a change already proposed.
- A change keeps the count it was proposed with, and a decision needs that count or the minimum, whichever is higher.
- Distinct people never include the proposer or the admin token. Two accounts that share one email address count as one person.
- Elevation and image requests and run node records keep one decider.
- When a kind needs a security admin, one of the approvers must be a super admin or security admin, judged on each approver's role at the last approval.
- Every approval checks that the target has not changed since the proposal.

**The last approval re-checks everyone.**

- Each approver, the last one included, is judged on their latest sign-in, never on an older browser session that still carries a role the newest sign-in removed.
- An earlier approval stops counting when its person was deactivated, the personal API token it was given with was revoked, their sessions were revoked, or they lost the role or the unit-admin grant. A role that can't be confirmed drops it too.
- A CLI refresh or a CLI sign-out never drops an approval.
- Sign-in records the roles claim on its own from this version. Earlier sign-ins already hold it inside the recorded groups, so they confirm the same role unless that group list was too long to keep in full.
- Approving again after a drop counts again. A person can take their own approval back while the change waits (`DELETE /governance/changes/{id}/approval`), whatever the minimum is now.
- A reject by anyone but the proposer needs a reason, and the last approval is refused while the proposer is deactivated.

**Who can approve, and whether the count can be reached.**

- Only people who have signed in can approve. People who never signed in are not counted until they do.
- "Can't reach" means too few people can still approve, or none of them is a security admin when one is needed.
- "Can't confirm" means some people cannot be counted: a group list too long to keep in full, or more than 2000 people.

**How many approvals each kind needs.** `GET` and `PUT /governance/approval-counts` (security admins) read and set each kind's count and whether one approver must be a security admin.

- A count is from the minimum to 9. A kind with no count of its own follows the default.
- The proposer never approves their own change, so a kind's pool is counted without one person. The page judges each kind on the count in force: the minimum when it is higher than the stored count.
- A save is refused (`422` `governance_approval_counts_unreachable`), for every caller, when a kind's own count, or a default above the minimum, is above that pool, everyone counted. A default at the minimum is never judged. A unit kind is refused when any unit is short, and the page shows its worst unit.
- When someone can't be counted, a save that raises a kind's count above the people who can be counted is refused; one that keeps or lowers it is saved.
- Changes that name a runner, and unit changes that set a mount's host path, are approved by super admins only, so both pools are counted.
- Each approval of a held edit counts the people again for every kind it raises, and refuses with the same `422` while one is short. The edit stays held.
- A save is refused when the security admins other than its proposer could not approve the next edit at the highest count, everyone counted.
- A person's edit is always held for the highest count in force, whatever the switch says. The admin token writes directly, recorded as a bypass.
- With the minimum unset the `PUT` is refused (`409`), and in local mode too (`503`).

## Export and restore

Profiles and their assignments live in Postgres, so `make reset` / `make reset-all` take them with the volume.

1. Export before a reset: `wardyn governance get > governance.json` (`GET /api/v1/governance`).
2. Restore after: `wardyn governance set governance.json`.

- `set` upserts every named profile **by name** (its unique handle), except the Default unit, which is the server's own and is never written or pruned. It upserts every membership by its natural key (unit name, subject_type, subject).
- A person's membership of one unit and of another are two memberships. Moving a person by editing the unit in the file adds the new membership and leaves the old one; removing it takes an explicit delete or a reviewed `--prune`.
- A profile the file does not mention is left alone. One present server-side but absent from the file is removed only with `--prune`, which also removes an omitted membership. It removes assignments before profiles, so a still-referenced profile never trips the delete-while-assigned refusal (`governance_unit_in_use`).
- `wardyn governance get > f && wardyn governance set f` is a no-op: unchanged rows are skipped rather than re-written, so a repeat `set` issues no writes and adds no audit rows.

## One file per platform

A platform can keep its part of governance in a repository file: its unit, the units below it, and their memberships, unit admins and deciders rules.

```
wardyn governance get --under platform > platform.json            # that unit and every unit below it
wardyn governance plan platform.json --under platform --prune     # the steps, deletes listed
wardyn governance set platform.json --under platform --prune --reason "team leads decide egress" --ticket CHG-1234
```

- `--under` takes a unit name or id. `set --under` writes through the same routes as the API, so a write held for a second approver is held exactly as a direct call is, and `--reason` and `--ticket` are written on each held change.
- The document must include the unit `--under` names. These are refused before anything is written, all in one error:
  - a unit outside the subtree, or a new unit whose parent is outside it,
  - a membership, an `admins` entry or a `deciders` entry on a unit outside it,
  - any restriction: restrictions are organisation-wide, so write them without `--under`.
- `--prune` compares against the subtree only, so it never deletes or clears anything outside it.
- A unit admin's `get --under` followed by `set --under` of that file writes nothing.
- `set --under` prints the subtree after the apply, the same shape `get --under` prints.

The `deciders` section is each unit's own rules by unit name, in the form `wardyn governance deciders set` takes. Rules a unit inherits are not in it.

- A document with no `deciders` key leaves every unit's rules alone, under `--prune` too, so a file written before the section existed never clears a rule. The `admins` and `restrictions` keys work the same way: a file without one leaves those unit admins or restrictions alone.
- A present section, even `{}`, is authoritative: `set` puts each listed unit's rules, and `--prune` clears the rules of every unit it omits. An empty `"admins": {}` or `"restrictions": []` with `--prune` removes them all; `get` prints no `restrictions` key when there are none.
- Rules are compared in the server's stored form (`240m` equals `4h`), so an unchanged rule is no write.
- Parents are written before children. When a parent's rule change is held, a child's rule that widens with it waits: the server refuses it as wider than the stored parent, and `set` lists it as deferred. Run `set` again after the parent's change is approved.
- Elevations (memberships with an end) are granted through requests and are not part of a document: `set` never writes or prunes them.
