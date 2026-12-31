<!-- Copyright 2025 The Wardyn Authors -->
<!-- SPDX-License-Identifier: Apache-2.0 -->

# Azure DevOps, per-user, on Entra ID

- **Applies to:** an Azure DevOps organisation whose sign-in is backed by Microsoft Entra ID (`dev.azure.com/<org>` or `<org>.visualstudio.com`), with a git provider row set to the `entra` lane,
  - and to a self-hosted Azure DevOps Server for the paste-your-own path (see [Azure DevOps Server](#azure-devops-server)).
- An Azure DevOps row no longer shares one credential. A shared personal access token (PAT) or shared SSH key is refused on these rows, so every clone and every REST call is made as the person who started the run,
  - and Azure DevOps itself names that person in its audit and push history.
- A sandbox holds an inert placeholder, not that credential: the proxy adds the real one on the way out ([how it reaches a run, and what a host that echoes headers can return](CREDENTIALS.md#residuals)). A run gets only the capabilities an administrator has granted, and anything beyond that is held for a decision rather than silently allowed or silently refused.

## Choosing how people connect

The row's `token_mode` chooses the credential a run authorises with:

| | `minted_pat` | `bearer` | `own_pat` |
|---|---|---|---|
| What a run carries | A PAT Wardyn creates for that run, in the person's name | The person's Entra access token | The PAT the person pasted in |
| What Azure DevOps lets it do | Only the scopes of the run's capabilities, for this organisation only | Every `vso.*` scope the person consented to | Whatever scopes the person chose |
| How long it lives | At most `pat_max_hours` (default 8, up to 168); replaced on renewal and widening; revoked on pause and at the run's end | About an hour, renewed | At most `pat_max_days` (default 30, up to 90); Wardyn cannot revoke it |
| What Wardyn stores | The person's Entra refresh token, which can create tokens | The person's Entra refresh token | The pasted PAT, sealed, readable by its owner only |
| Needs in Entra | `vso.pats` and `vso.pats_manage` on Wardyn's own sign-in app, admin consent, and a client secret on that app | The capability permissions below, and **not** the two token permissions | Nothing |
| Organisation policy that can block it | "Restrict personal access token (PAT) creation" | None | None |

- **In every mode Azure DevOps records the person as the actor, not the run.** It cannot tell the agent's actions from the person's own; only Wardyn's audit log can.
- **`minted_pat` is the recommendation, and the console starts a new row on it.**
- It is the only mode where Azure DevOps itself holds the run to what it was granted.
- A row stored without a `token_mode` (every Entra row from 0.8.1) still reads as `bearer`, so nothing changes for it until an administrator chooses.
- Use `bearer` where the organisation restricts PAT creation and will not add Wardyn's people to the allow list.
- Use `own_pat` where Entra sign-in is not available; it is also the only way onto Azure DevOps Server, git only (see [Azure DevOps Server](#azure-devops-server)).
- One deployment chooses between the first two: `minted_pat` needs Wardyn's app to hold the token permissions, and `bearer` refuses to run when the app holds them (see [Two layers of enforcement](#two-layers-of-enforcement)).

## The app registration

- There is no new app to create.
- Wire this into the same app registration Wardyn already uses for console sign-in: the one the organisation's Entra tenant already trusts and that people already consent to when they sign in to Wardyn itself.
- That means per-run tokens need Wardyn's console to sign in with Microsoft Entra ID (`WARDYN_OIDC_ISSUER` is your tenant's issuer).
- If Wardyn signs in with another identity provider, there is no such app: use Entra sign-in (`bearer`, with an app registration of its own) or `own_pat`.
- The Azure DevOps API resource is `499b84ac-1321-427f-aa17-267ca6975798`.

### For per-run tokens (`minted_pat`)

- On that app registration, under **API permissions → Add a permission → Azure DevOps → Delegated permissions**, add exactly two permissions:
  - `vso.pats`
  - `vso.pats_manage`
- Keep `openid` and `offline_access`.
- Wardyn requests both token permissions, because Microsoft names both as required for delegated PAT creation and management.
- No capability permission (`vso.code` and the rest) is needed in this mode, since the token Wardyn creates chooses its own scopes; remove any you added for an earlier release.
- **A `minted_pat` row must name Wardyn's own sign-in app**, the same tenant and client id the console signs in with (`WARDYN_OIDC_ISSUER`, `WARDYN_OIDC_CLIENT_ID`), and that app must have a client secret.
- Wardyn sends the console's secret to no other application, so a row naming a different app has no secret to redeem with and is refused.

What has to happen in your tenant, and who does it:

1. **Add the two permissions** (above).
   - The app's owner, an Application Administrator or a Cloud Application Administrator.
2. **Grant admin consent** (**App registrations → API permissions → Grant admin consent**).
   - A Cloud Application Administrator, an Application Administrator, an AI Administrator, a Privileged Role Administrator, or a custom role that can grant permissions to applications.
   - Entra's recommended user-consent policy lets people consent only to low-impact permissions, so plan on an administrator doing this once.
   - After that, each person's connection is captured silently when they sign in to Wardyn.
3. **The redirect URI**, only if you did not use Azure DevOps sign-in before: a **web** platform entry pointing at your own Wardyn address.

   ```
   https://<your-wardyn-address>/api/v1/scm/azure-devops/callback
   ```

   It serves the separate **Connect Azure DevOps** door, which is the fallback when consent was not captured at sign-in.
4. **The Web platform, then a client secret**, only if Wardyn runs without a secret (`WARDYN_OIDC_CLIENT_SECRET` unset, a public client).
   - Under **Authentication**, make sure the console redirect URI (`WARDYN_OIDC_REDIRECT_URL`) is registered under the **Web** platform, not Single-page application or Mobile and desktop.
   - Then add a client secret to the app and set `WARDYN_OIDC_CLIENT_SECRET`.
   - A secret presented for a redirect that is still on a public-client platform fails with `AADSTS700025` ([Microsoft's auth code flow][acf]).
   - This mode requires a confidential app, because the stored refresh token can create tokens and must not be redeemable without a secret Wardyn holds:
     - Saving a `minted_pat` row is refused (a 400) when it names another app, when the console has no secret, and when there is no OIDC sign-in at all.
     - A daemon that starts with such a row logs an error and leaves the row unusable:
       - the console's sign-in asks for none of its permissions,
       - and a launch or a person's Settings card says the row needs Wardyn's own sign-in app with a secret.
     - The redemption for a token create is refused without the secret, whatever wrote the row.
   - The secret is the one the console's OIDC sign-in already uses; nothing new is pasted into the row.

The steps that follow are in Azure DevOps, under **Organization settings**:

5. **If "Policies → Restrict personal access token (PAT) creation" is on**, add the people who use Wardyn (or their group) to its allow list.
   - A Project Collection Administrator does this.
6. **Recommended: "Microsoft Entra → Enforce maximum personal access token lifespan" on.**
   - An Azure DevOps Administrator does this.
   - It is what bounds a stolen connection (see [What bounds a token-creating credential](#what-bounds-a-token-creating-credential)).

- Only admin consent (step 2) is always required.
- The Web platform and client secret (step 4) and the allow list (step 5) are conditional, and the lifespan policy (step 6) is recommended.

**The order that works: enable, sign in, check.**

1. Make the Entra and Azure DevOps changes above.
2. **Enable the row.** In **Settings → Workspace providers → Azure DevOps**, choose *Wardyn creates a short-lived token for each run*, fill in the tenant and client ids, then save and turn the row on.
3. **Sign in** to Wardyn, or sign in again if you were already signed in. A person's connection is captured at sign-in, and only for a row that is on.
4. Run **Check organisation settings** on the row (see [below](#check-organisation-settings)). It uses your own connection, so it has nothing to test until you have signed in with the row on.

[acf]: https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-auth-code-flow

### For Entra sign-in (`bearer`)

- The Entra access token carries every scope granted to the app, so this mode needs the app to hold **no** token permission.
- On the same app registration, add **delegated permissions** for the Azure DevOps API resource.
- The scopes to add are the granular `vso.*` permissions that back the capability ceiling you intend to grant (see [Capabilities](#capabilities) below).
- These tables list every scope Wardyn can request, and which capability needs each one.
- There is one read per Azure DevOps area, and each read requests only its own scope.
- Add the scopes of the reads some row's ceiling will hold — or all of them:

| Scope | Needed by | Reads |
|---|---|---|
| `vso.build` | `build_read` | Builds and pipelines |
| `vso.code` | `code_read` | Repositories, commits, branches, pull requests, branch policies, and code search |
| `vso.graph` | `identity_read` | The organisation's groups and users |
| `vso.identity` | `identity_read` | Directory identities |
| `vso.memberentitlementmanagement` | `identity_read` | User and group entitlements |
| `vso.packaging` | `packaging_read` | Feeds and packages |
| `vso.profile` | `project_read` | The signed-in person's profile and organisation list |
| `vso.project` | `project_read` | Projects and project collections |
| `vso.release` | `release_read` | Classic releases |
| `vso.securefiles_read` | `library_read` | Secure files |
| `vso.serviceendpoint` | `serviceendpoint_read` | Service connections |
| `vso.test` | `test_read` | Test plans, runs, and results |
| `vso.variablegroups_read` | `library_read` | Variable groups |
| `vso.wiki` | `wiki_read` | Wiki pages |
| `vso.work` | `work_read` | Work items, boards, and work-item search |

Add these only for the capabilities some row's ceiling will reach:

| Scope | Needed by | Grants |
|---|---|---|
| `vso.code_write` | `code_write`, `pr`, `pr_create`, `pr_vote`, `pr_complete`, `policy_admin`, `policy_bypass` | Push commits, move refs, work on pull requests, and edit branch policies |
| `vso.code_manage` | `repo_admin` | Create, rename, and delete repositories |
| `vso.security_manage` | `security_admin` | Change Azure DevOps permission assignments |
| `vso.graph_manage` | `security_admin` | Create and change the organisation's groups and memberships |
| `vso.identity_manage` | `security_admin` | Change directory identities |
| `vso.serviceendpoint_manage` | `serviceendpoint_admin` | Create and change service connections |
| `vso.build_execute` | `build_execute`, `build_admin` | Queue pipeline runs, and edit pipeline definitions |
| `vso.release_execute` | `release_execute` | Create, deploy, and delete classic releases |
| `vso.release_manage` | `release_admin` | Edit classic release pipelines and answer release approvals |
| `vso.work_write` | `work_write`, `work_admin` | Create and update work items; delete them and manage areas, iterations, fields and tags |
| `vso.wiki_write` | `wiki_write` | Create and update wiki pages |
| `vso.packaging_write` | `packaging_write` | Publish, promote, deprecate, and unlist package versions |
| `vso.packaging_manage` | `packaging_manage` | Delete package versions, and create, change, and delete feeds |
| `vso.project_manage` | `project_admin` | Create, change, and delete projects |

- Several capabilities share one scope (`code_write`, `pr`, `pr_create`, `pr_vote`, `pr_complete`, `policy_admin` and `policy_bypass` all need `vso.code_write`, and `work_write` and `work_admin` both need `vso.work_write`, because Azure DevOps offers no narrower one). One capability can need several (`security_admin` needs three).
- The capability, not the scope, is what Wardyn checks on each request.
- Also add `openid` and `offline_access` — Wardyn holds a refresh token per person, not a one-time code,
  - so it can renew an access token as runs need one without asking anyone to sign in again for every run.
- Microsoft's own scope reference flags `vso.code_write`, `vso.code_manage`, `vso.build_execute`, `vso.packaging_write`, `vso.security_manage`, and `vso.serviceendpoint_manage` as **high privilege**.
- That is not a reason to avoid them
  - a contributor needs `vso.code_write` to push
  - but it is the reason the capability ceiling exists as a second, narrower gate on top of the token (see [Two layers of enforcement](#two-layers-of-enforcement)):
    - granting the scope on the app registration makes a capability *available* to be granted per row;
    - it does not hand every signed-in person `security_manage` or `serviceendpoint_manage` just because the app registration can ask for it.
- Add only the rows in the second table above whose capability you actually intend some row's ceiling to reach —
  - `vso.security_manage` and `vso.serviceendpoint_manage` in particular are worth a second look before adding, since they reach permission assignments and service-connection secrets respectively rather than anything scoped to a single repository.
- Grant **administrator consent** for these scopes.
- Azure DevOps publishes all of them — including `vso.security_manage` and `vso.serviceendpoint_manage` — as user-consentable,
  - so a person can consent for themselves at their first sign-in;
  - granting once as an administrator simply means nobody is asked,
  - and a tenant whose consent policy restricts user consent will require it anyway.

Add the callback as a registered **redirect URI**, a **web** platform entry pointing at your own Wardyn address:

```
https://<your-wardyn-address>/api/v1/scm/azure-devops/callback
```

- **Nothing new is pasted into Wardyn for this.**
- The exchange is authorization-code with PKCE,
  - and it reuses whatever credential your console sign-in already has:
    - on the usual web-platform registration that is the client secret already configured for OIDC login (`WARDYN_OIDC_CLIENT_SECRET`),
    - and on a public-client registration there is no secret to hold at all.
- Either way the only new configuration is the tenant and client IDs on the row itself, plus the redirect URI above on the app registration.

> [!WARNING]
> **Do not add `vso.pats`, `vso.pats_manage`, `vso.tokens`, `vso.tokenadministration` or `user_impersonation` to this app.**
> A run's request on a `bearer` row is refused when the person's grant names any of them, with a reason that says to remove them: a token carrying them would let a run create tokens.
> Removing them from the app does not change what a person already consented to; they sign in again.

### For your own token (`own_pat`)

- No app registration is needed. See [Your own token](#your-own-token-own_pat).

## The row your admin adds

- An administrator turns this on per git provider row, not globally.
- The fields that matter, for the default per-run-token mode:

```jsonc
{
  "base_urls": ["https://dev.azure.com/<org>"],   // your organisation's address
  "lanes": ["entra"],                              // the new credential lane
  "credential_source": "per_user",                 // each person signs in themselves
  "entra": {
    "tenant_id": "<your Entra tenant guid>",
    "client_id": "<the app registration above>",
    "capability_ceiling": ["code_read", "project_read", "work_read", "code_write", "pr", "policy_admin"],
    "default_profile": ["code_read", "project_read"], // what a run starts with, before any escalation
    "token_mode": "minted_pat",                    // or "bearer", or "own_pat"
    "pat_max_hours": 8                             // longest a run's token lives; 1 to 168, default 8
  }
}
```

- `token_mode` is one of `minted_pat`, `bearer` and `own_pat` (see [Choosing how people connect](#choosing-how-people-connect)).
- `pat_max_hours` applies to `minted_pat`: 1 to 168, and 8 when unset.
- `pat_max_days` applies to `own_pat`: 1 to 90, and 30 when unset.
- The console says "Enter 1 to 168 hours." or "Enter 1 to 90 days." for a value outside the range.
- `tenant_id` and `client_id` are required for `minted_pat` and `bearer`, and not for `own_pat`.
- A `minted_pat` row must name Wardyn's own sign-in app (see [For per-run tokens](#for-per-run-tokens-minted_pat)).
- A `bearer` row may not name the `client_id` that a `minted_pat` row names: that app holds the token permissions, and Entra hands every token it issues all of them.
- Saving such a pair is a 400.
- **Azure DevOps Server** is a different row, with no `entra` block: `{"base_urls": ["https://<host>/<collection>"], "lanes": ["pat"], "credential_source": "per_user"}`.
  - The address must name the collection (`https://host/DefaultCollection`, or `https://host/tfs/DefaultCollection` under a virtual directory: one or two path segments).
  - See [Azure DevOps Server](#azure-devops-server).
- No secret is pasted onto this row.
- The tenant and client IDs identify the app registration; the credential itself is captured per person at sign-in and never touches the row.

> [!IMPORTANT]
> **A shared credential is refused on an Azure DevOps row.**
> A `pat` or `ssh` lane on an `azure_devops` row is a 400 at both write doors, including `PUT /site-config` from MDM, and an empty `lanes` on such a row no longer expands to the shared git lanes.
> See [Upgrading](#upgrading) for what happens to rows stored before this.

- Once the row carries the `entra` lane, **Workspace providers → Git → Azure DevOps** edits these fields in the console:
  - how people connect (the three choices above, with the longest token life or expiry), tenant and client IDs,
  - **Allow REST API calls** (`rest_api`),
  - the ceiling (**What runs may ever do**) and the default profile (**What a run gets by default**),
  - saved with the rest of the providers document.
- An Azure DevOps row no longer shows lane checkboxes or a place to store a shared token or key:
  - **Add provider** writes the `entra` lane with a token choice,
  - and an Azure DevOps Server address makes the row a git-only per-person token row.
- A default box stays disabled until its capability is on the ceiling, and a default left outside a narrowed ceiling blocks the save; the server refuses it too.
- **The ceiling is the hard bound; the default profile is where a run starts.**
- A run may ask for anything up to the ceiling and have it held for approval; it can never reach past the ceiling at all.
- Reads are the recommended default profile — every write, including push, then starts as something a run has to ask for rather than something it already has.
- An empty default profile means `code_read` and `project_read`, so the ceiling must hold both when the default is left empty.
- **A run policy can choose the run's capabilities instead.**
- A policy's `azure_devops_capabilities` replaces the default profile for the runs it governs, so a saved policy in **Policies** works as a saved access profile —
  - for example `["code_read", "code_write", "pr", "project_read"]` for a contributor, and `["code_read", "policy_admin"]` for someone who manages branch policies.
- It chooses only within the ceiling: a run naming a capability outside it is refused at launch and granted nothing.
- See [POLICIES.md](POLICIES.md).
- **For a member, only what an admin granted stands.**
- When a member (or an admin in the user view) launches, the policy's list stands only where it is in this row's default profile
  - or in the Azure DevOps list of the governance profile that applies to them
  - (the default policy's list when none is assigned).
- That holds whether the list came inline, from a saved policy (assigned to them or not) or from a preset.
- Anything else the list names is not standing access: under `deny_with_review` the run asks for it mid-run and a person decides, and under `always_deny` it is refused.
- A narrower list is always honoured, so a member who picks `["code_read"]` gets exactly `code_read`.
- A list that leaves nothing they may hold refuses the launch with reason `ado_capabilities_none_permitted`; it never falls back to the default profile.
- A list that still reaches past the row's ceiling is refused at Review and in the policy preview with `ado_capabilities_above_ceiling`, as launch would.
- An admin's own run keeps its policy's list, bounded by the ceiling alone.

## What a member sees

- Someone whose org path is served by an `entra` row connects once.
- In `minted_pat` mode that happens when they sign in to Wardyn:
  - the console's sign-in asks for the two token permissions and for `offline_access`, never for a capability permission,
  - and Wardyn stores the grant sealed in that person's own namespace.
- Where consent was not captured there, the **Connect Azure DevOps** door in Settings does the same through a redirect to Azure DevOps' own login.
- From then on, their clones and their Azure DevOps REST calls are authorised as *them*, not as a shared account.
- On an Azure DevOps Services run in a Linux or macOS sandbox, the Azure CLI is signed in too: `az account show` answers with one tenant-level account in the row's tenant.
  - `az rest --resource 499b84ac-1321-427f-aa17-267ca6975798 --url https://dev.azure.com/<org>/...` is authorised as the person, under the same request check as any other REST call.
  - The CLI's token cache holds an inert placeholder. On `login.microsoftonline.com` the proxy answers the tenant's public sign-in document and refuses every token request; on the organisation's hosts it adds the person's credential.
  - No allowlist entry opens `login.microsoftonline.com`: the proxy admits it for that door alone and never connects to it. The run's host marks list it as opened outside the allowlist.
  - A run that also attaches an Azure CLI component keeps that component's profile, with Azure DevOps added to its cache.
  - With the sign-in on, the run never reaches Microsoft's real sign-in page. No first-use approval is asked for `login.microsoftonline.com`, and an in-sandbox `az login` or a desktop browser sign-in to Microsoft gets the proxy's refusal.
  - There is no Azure CLI sign-in in these cases:
    - the run's policy allows or denies `login.microsoftonline.com` (by name or a `*.` wildcard), or allows all egress;
    - the owner's governance profile or the Wardyn boundary denies `login.microsoftonline.com`, or allows a list that lacks it on port 443;
    - the organisation relays the run's Azure DevOps token (`via_org`);
    - a registered runner does not advertise support;
    - a remote-hosted runner cannot prove its proxy is Wardyn 0.11.0-rc.12 or later.
  - The official release tag qualifies as that proof. A mirror must be pinned by digest. Its manifest, index or verified image config must match a stamp from the release of the binary checking it.
- A run's credential covers an onboarded workspace's repositories and the run's own `repo` alike.
  - It never covers `devcontainer_repo`, which the server clones.
  - `inline_policy.workspace_repos` naming a repository that is not onboarded is still refused.
- A run that names an Azure DevOps repository but does not get the credential starts without it and says why, in its Credentials panel, `wardyn run get` and its clone failure line.
- A run with no person behind it (an operator token, local mode or a service identity) starts without the credential; a device is still refused.
- A person who has not connected cannot launch against the row:
  - the launch is refused ("You are not connected to Azure DevOps — connect and start the run again"),
  - and a run that reaches dispatch without a stored connection fails with "Connect Azure DevOps once before launching; Wardyn creates the run's token from that connection."
- Their state shows in Settings and in `/me/scm-access`, and a launch is refused with the sentence for the state they are in.
- Every sign-in that captures a connection on a `minted_pat` row is audited as `ado_pat.connect`.
- **Disconnecting revokes the tokens of the person's runs in progress**, and those runs lose Azure DevOps access.
- The Settings card asks first: "Disconnecting revokes the tokens of any of your runs in progress. They lose Azure DevOps access."
- `DELETE /api/v1/scm/azure-devops/connection` revokes every live token created in the person's name (each audited `ado_pat.revoke`, reason `disconnect`), then deletes their stored sign-in, writes `ado_pat.disconnect` and answers `204`, also when nothing was stored.
- When a token it tried to revoke may still work (Azure DevOps refused, or the revoke did not finish), it answers `200` with `tokens_revocation_failed: true` and a `detail` naming the remedy instead.
- It deletes the person's sign-in under every Azure DevOps row, disabled or withdrawn ones too, so a re-enabled row needs a fresh sign-in.
- A connection captured at console sign-in is captured again at the person's next sign-in.
- **Offboarding tries to revoke the person's live tokens first.**
- `DELETE /people/{principal}/credentials`, and the `credentials` scope of `POST /people/{principal}/erasure`, revoke every live token created in their name (each audited `ado_pat.revoke`, reason `offboarding`), then delete the stored grant.
- A revoke Azure DevOps refuses for good (no permission, say) is audited `ado_pat.revoke.failed`; the erase goes on, and its answer and audit row carry `tokens_revocation_failed: true` and a `detail`: that token may still work until it expires.
- An erase run again before that token expires says so too.
- A revoke that does not finish (no answer, a timeout, a server error) erases no stored credentials. The erase answers `503` `credential_erase_revoke_unfinished`, and running it again is another attempt that revokes the token and erases once the revoke finishes.
- That holds for stored credentials only. A `POST /people/{principal}/erasure` with several scopes runs `credentials` last, so scopes before it, such as run outputs, tasks and recordings, may already be erased and stay erased; its 503 says which.
- `/me/scm-access` adds, on a row that creates tokens, `token_mode: minted_pat`, `last_token` (when the newest token was created and expires, once its record is closed when that was and why, and `revoke_failed` or `revoke_pending` when a revoke failed) and `default_profile`.

That has two consequences:

- **Azure DevOps' own audit and push history name the person**, not a shared service account.
  - There is nothing Wardyn-side to reconcile: Azure DevOps answers with the real person.
  - In `minted_pat` mode the organisation's audit log also records a token create and a token revoke for each token,
    - and the person gets an email when each token is created and before it expires.
- **A repository they cannot read answers `TF401019`** — Azure DevOps' own "you do not have permission" response, not a Wardyn refusal.
  - The forge enforces per-user authorization once the credential belongs to a real person instead of an admin's shared token.

## How a run's token lives (`minted_pat`)

- One PAT per run, in the person's name. The sandbox holds an inert placeholder, not the PAT ([how a credential reaches a run](CREDENTIALS.md)).
- A run can hold several live tokens over its life (renewal and widening add one and leave the older to expire), none wider than the newest.
- **At launch**, Wardyn redeems an access token from the person's stored grant and creates a PAT named `Wardyn run <first eight characters of the run id>`.
  - It is scoped to this organisation only,
  - names only the scopes the run's capabilities map to (the tables above),
  - and expires at the sooner of `pat_max_hours` from now and the run's deadline plus fifteen minutes, but never sooner than fifteen minutes from now.
  - Wardyn records the PAT's identity (never its value) before first use, so a crash between the create and the first use still leaves a record to revoke.
  - A token that cannot be recorded is revoked at once and never handed out.
- **The proxy adds it** to the outbound request as HTTP Basic (`Authorization: Basic base64(":" + PAT)`) on both git over HTTPS and REST.
  - The value is kept sealed in Postgres under the run owner's key (so any replica serves it, and an erasure deletes it)
    - and crosses the hop to the run's proxy,
    - and its raw, base64 and header forms are masked in output.
  - A run with no token on record (a pause revoked it, or its state was lost) gets a new one on its next request (audited with reason `restart` or `resume`),
    - and the older one is left to expire, or is revoked when the run ends.
  - Tools that insist on a PAT in an environment variable get an inert placeholder, and the proxy swaps the real credential in.
- **Renewal happens on requests, not on a timer.**
  - Within ten minutes of the current token's expiry, the next request that asks Wardyn for the run's credential creates the next token, once, however many hosts ask; the other hosts get it from there.
  - The old token is never revoked early.
  - If the create fails, the current token keeps working until it expires and the next request tries again;
    - if the person's sign-in has ended by then, requests are held for a sign-in (see [Conditional Access and token lifetime](#conditional-access-and-token-lifetime)).
  - The run page says: "Wardyn couldn't renew this run's token, so it stops working at {time}. Sign in to Azure DevOps again to keep this run going."
- **When access widens**, whether an approver chose **allow once** or **allow for this run**, Wardyn creates a new PAT with the combined scopes and gives it to the host that asked at once.
  - The other hosts keep the narrower token until their own next request, or until Azure DevOps refuses it for a missing scope; either way they end up on the combined one.
  - The narrower token is not revoked early: it expires at its own time.
  - Access never goes past the row's ceiling.
  - A one-time approval widens the token for the rest of the run,
    - and the approval card says so: "Approving adds this access to the run's token for the rest of this run, even for a one-time approval."
- **A refused token heals.**
  - The proxy keeps one credential per Azure DevOps host, and Wardyn cannot reach it.
  - When Azure DevOps answers a request with a 401 or a sign-in page, the proxy drops that host's credential, asks Wardyn again naming the token it held,
    - and retries the request once where it can send the same request again:
      - one with no body, one whose body it already read whole (up to 256 KiB),
      - a git `info/refs`,
      - and a git fetch within that size.
  - **A push is never retried**; its credential is still dropped, so the next request uses a fresh one.
  - If the refused token is the run's current one, Wardyn creates a fresh one and revokes the refused one, at most once per run per minute (audited `ado_pat.mint`, reason `upstream_401`).
  - Each healed request is recorded as `brokered:ado:reresolved` (REST) or `brokered:ado-git:reresolved` (git).
- **Pausing a run revokes every one of its tokens** and resuming creates a new one.
  - A paused run gets no token: Wardyn refuses to create one until it resumes.
  - After a resume the first request finds its credential revoked and heals as above.
  - The run page says: "Paused: this run's token was revoked. A new one is created when the run resumes."
- **Every live token is revoked** when the run completes, fails or is cancelled, on kill, when the run's lease is lost,
  - when Wardyn reconciles a run after a restart, on the sandbox sweeps and the idle stop,
  - when the row's access changes under a running run so the run's request is refused (`drift`),
    - a change reaches a run using Azure DevOps within 10 minutes on the cluster, 15 on a runner; to cut it at once, pause or end it,
  - when the person disconnects, and when an admin erases the person's credentials.
  - A sweep at boot and every five minutes revokes any token a crash left behind, and closes the records of tokens past their expiry without a revoke call.
- **If a revoke fails**, Wardyn records `ado_pat.revoke.failed`.
  - A revoke that could not complete (a timeout, an HTTP 408, 425 or 429, or a 5xx) stays recorded,
    - and the sweep retries it until the token expires, for a run that has ended and for one that is still running.
  - One that Azure DevOps refused for good, or whose sign-in has ended, is closed, and the token stops working at its own expiry, at most `pat_max_hours` after it was created.
  - An Azure DevOps Project Collection Administrator can revoke it earlier through the Token Administration API, which can take up to an hour to apply.
  - Revoking a PAT does not guarantee that a connection already open ends.
- **The run page lists the tokens a run held**, oldest first (`GET /api/v1/runs/{id}/ado-tokens`):
  - when each was created and expires and, once its record is closed, when and why
  - (`run_end`, `kill`, `pause`, `drift`, `disconnect`, `offboarding`, `upstream_401`, `sweep`, `unrecorded`, or `expired` for a token that reached its expiry, and whether its revoke failed).
  - It never carries a token value or an authorization id.
  - The run's owner and admins read it; anyone else gets the run's own `404`.

## On a laptop runner (local placement)

- Connect Azure DevOps at the organisation's console, as for any run. Nothing about Azure DevOps is configured or captured on the laptop.
- A run placed on the person's own runner gets the credential its `token_mode` allows:

| `token_mode` | What the run gets on a laptop | Why |
|---|---|---|
| `own_pat` | The person's own PAT, only when the Azure DevOps row is theirs and the PAT is stored in their own namespace; otherwise refused ([`internal/api/run_placement_intents.go#Server.localADOOrigin`](../internal/api/run_placement_intents.go)) | It is their credential |
| `minted_pat` | Off by default. The per-run token, `runner_resident`, on a person's own runner only, behind the delivery policy for the runner's trust class and the connection's opt-in; or `via_org`, behind `runner_via_org` ([below](#via-the-organisation-via_org)). Otherwise `runner_posture_unmet` (floor or posture unmet) or `placement_credential` | The organisation mints it for the run |
| `bearer` | Refused, opted in or not (`placement_credential`) | The organisation holds the token |

- A super admin opts a connection in with `entra.runner_resident` on `PUT /workspace-providers`. It is off by default and audited on `workspace_provider.write`.
  - Under `WARDYN_GOVERNANCE_SECOND_HUMAN` a policy change waits for a second person.
- **Where the token is.** The runner's proxy fetches it from the organisation over the runner's relay, as on the cluster, and renews it before expiry. It is held only in the memory of the runner's proxy, on the person's own computer, at most `pat_max_hours` (default 8): never on disk or in the keystore. Root on that computer can read it.
  - The sandbox holds only inert placeholders (`AZURE_DEVOPS_EXT_PAT` and the Azure CLI's token cache); the proxy adds the token to requests on the way out. A host that echoes request headers can return it to the sandbox ([residuals](CREDENTIALS.md#residuals)).
  - `entra.runner_resident_sandbox` has no effect in this version and can no longer be turned on: no run reads it, the sandbox sees the same placeholder and the token is not put in it.
    - `PUT /workspace-providers` refuses a row that turns it on. `PUT /site-config` saves the row with it off, so a file applied on every boot keeps applying.
    - A connection already stored with it on keeps loading, and saving its other settings keeps it.
  - Posture: the class has no requirement of its own. The `ado_minted_pat` row of the delivery policy, global or per `by_trust`, may carry `require_posture` with `mdm_managed`, `disk_encrypted` and `os_min` per OS. Every fetch judges it against the posture the runner reports. A runner that reports no posture fails every posture requirement. A run with a confinement floor is refused (`runner_posture_unmet`).
- Write access is as on the cluster: read by default; `code_write` and pull requests through the capability approval.
- **Each fetch is judged again** against the policy, the runner's owner, trust class and posture, and the opt-in. A refusal answers `delivery_runner_resident` and revokes the run's token at Azure DevOps (`drift`).
  - The proxy fetches at most 15 minutes apart, so a withdrawn opt-in or a policy, trust or posture change cuts the run within 15 minutes. To cut it at once, end or pause it.
  - Renewal, widening, pause and resume, and every revoke work as on the cluster.
- If the organisation is unreachable, the proxy stops injecting the token at most 30 minutes after its last fetch, and a restarted proxy does not start.
  - On the cluster, a `minted_pat` proxy stops adding it after at most 25 minutes.
- A stored git token for an Azure DevOps host is never `runner_resident` (`placement_credential`).
- Pinned by `TestLocalEligibility_ADOResidentIsOffByDefault` ([`internal/placement/resident_test.go`](../internal/placement/resident_test.go)) and `TestMintedPATLocal_` ([`internal/api/runs_dispatch_ado_pat_local_test.go`](../internal/api/runs_dispatch_ado_pat_local_test.go)).
- The refusal is `classifyCredential` ([`internal/placement/eligibility.go`](../internal/placement/eligibility.go)).
- Where each thing lives is in [Managed laptops: client-mode runners](operations/hybrid-laptops.md#where-each-thing-lives). The delivery rules are in [Credential delivery (OD-12)](design/0.9/PLAN.md#7-credential-delivery-od-12).

### Via the organisation (`via_org`)

- `entra.runner_via_org` (labelled "Allow on runners via the server") is a per-connection setting on `PUT /workspace-providers`. It is off by default, applies only to `minted_pat` rows (an `own_pat` row is refused) and needs no `runner_resident`. The switch is the connection's whole consent; the delivery policy must also send `ado_minted_pat` `via_org` (**Keep in the organisation**, under **Governance → Runner credentials**).
- The token stays on the server. The runner sends the run's Azure DevOps traffic to Wardyn, and the organisation's engine runs the gate, holds and push rules and adds the token. The runner never holds it.
- **What the runner must meet.** Any runner owner is served, an organisation's cluster runner included. The run is refused (`placement_credential` or `runner_posture_unmet`) unless:
  - the runner has a known trust class;
  - the run has no confinement floor, because a runner-asserted class never meets one;
  - the `ado_minted_pat` row's `require_posture` is met. A Kubernetes runner reports no posture, so a row with `require_posture` refuses every Kubernetes runner;
  - the runner and the proxy image are 0.10.1 (any release candidate) or later. An older one is refused with "This run was not launched: its runner cannot reach Azure DevOps via the organisation; update wardyn-runnerd and the proxy image to 0.10.1 or later". An image that names no release (a digest, a development tag) passes.
- **Bounds of the relay**, per run: 16 streams, 8 GiB per server replica (reset on restart) and 10 minutes idle. A request through the organisation's proxy waits at most 9 minutes in all for approvals and sign-in.
- Every open stream ends, and the engine is released, when the run's runner goes offline or an idle pause takes effect, so Azure DevOps stops at once.
- **A paused run.** Every request a paused run sends through the organisation (`via_org`) is refused `409 run_paused` until the run is resumed: Azure DevOps, GitHub and `api_key` credentials alike (`refuseViaOrgEndedRun`).
- **Withdraw.** The token's `via_org` delivery is judged again when the connection's `runner_via_org` switch, token mode or disabled flag, the delivery policy, or the runner's posture changes.
  - A withdraw revokes the run's tokens at Azure DevOps (`drift`). A write that withdraws also restarts this server replica's organisation proxy for the run, ending its open `via_org` requests. Another replica's organisation proxy is not restarted: its next token refresh is refused, at most 15 minutes later. A later Azure DevOps request is refused (`placement_credential`).
  - A change made outside those settings is caught at the next token refresh, at most 15 minutes apart while the run uses Azure DevOps. It is refused there without ending the run's other requests.
  - A change of the runner's trust class does not affect `via_org` delivery: it is never trust-gated (`DeliveryPolicy.Validate`, `DeliveryPolicy.ForTrust`, `ViaOrgADOAdmits`).
- A global `via_org` row of the delivery policy applies to every runner and turns `runner_resident` off for that class; a per-trust row cannot deliver `via_org` or override one.
- Pinned by `TestViaOrgADORunnerReady` and `TestHandleViaOrg_ADOGitRouteIsTheGrantsAndBrokered` ([`internal/api`](../internal/api)).

## Check organisation settings

- On a `minted_pat` row, an administrator runs **Check organisation settings**.
- It is admin only (`POST /workspace-providers/git/{id}/org-check`), it needs a signed-in browser session, and it works only on the enabled row that is the deployment's sign-in row: any other row answers as an unknown one.
- It uses the administrator's own connection, so it follows the [setup order](#for-per-run-tokens-minted_pat).
- It does three things:

1. It tries to redeem the administrator's connection and requires both token permissions. Missing: "Your app registration doesn't have the Azure DevOps token permissions yet. Add vso.pats and vso.pats_manage and grant admin consent." Present: "Your app registration has both Azure DevOps token permissions."
2. It creates a canary PAT scoped `vso.profile` that lives as long as `pat_max_hours`, then revokes it.
   - If Azure DevOps refuses because of the lifespan policy, the row's longest token life is above the organisation's maximum: "Longest token life is above your organisation's maximum token lifespan. Lower it to {n} hours or less."
   - Any other refusal ends the check with the policy shown as unknown.
3. It creates a second canary that lives 364 days, inside Azure DevOps' one-year cap, and revokes it at once. The organisation's maximum-lifespan policy is reported:
   - **on**, only when Azure DevOps answers `patLifespanPolicyViolation`: "Maximum token lifespan is on, and tokens of {hours} hours are allowed."
   - **off**, when the token was created: "Maximum token lifespan is off in Azure DevOps. A stolen connection could create tokens that last up to a year. Turn it on under Organization settings → Microsoft Entra."
   - **unknown**, on any other answer (`invalidValidTo` included), never read as on: "Wardyn couldn't tell whether your organisation's maximum token lifespan is on. Azure DevOps answered: {error}." The answer carries `lifespan_error`, Azure DevOps' own error name or `HTTP <status>`.

- Wardyn cannot read the organisation's policies; the check infers them from what Azure DevOps accepts, and costs the administrator two token-created emails.
- Both canaries are revoked at once, on a context that outlives the request;
  - one that cannot be revoked is named in the answer (`unrevoked`) and audited as `ado_pat.revoke.failed`, and the administrator revokes it under **Personal access tokens**.
- The result is shown on the row and recorded as `ado_pat.org_check`.

## When the organisation blocks token creation

- If "Restrict personal access token (PAT) creation" is on and the person is not on its allow list, the launch is refused with a reason that names the policy,
  - the person's Settings card reads "Blocked by your organisation",
  - and each refusal is audited as `ado_pat.mint.denied`.
- The card keeps that state until a token is created or fifteen minutes pass; after that a launch goes through and the run's own create checks again.
- When the administrator's own **Check organisation settings** is refused by the policy,
  - the row shows a banner naming them
  - ("Azure DevOps refused to create a token for {person}: your organisation restricts who can create personal access tokens. Add the people who use Wardyn to that policy's allow list, or switch to Entra sign-in.") with a button that switches the row to Entra sign-in.
- The row shows the same banner, with no check run, naming the person whose launch the organisation refused in the last seven days.
  - The administrator sees it when the row opens after a member's mint is refused, not only after their own check.
- The simplest fix is the allow list: one Project Collection Administrator action adding the people who use Wardyn or their group.
- Switching the row to `bearer` is the alternative; it needs the Entra changes above (the app must drop the token permissions).
- Nothing falls back silently to another credential.
- Wardyn could not measure ahead of time how your organisation's creation policy answers through the API; it reads an `accessDenied` answer as the policy.
- The refusal reasons a launch or a check can carry:

| Reason | Meaning |
|---|---|
| `ado_pat_policy_blocked` | The organisation restricts who may create PATs, or the person is not allowed |
| `ado_pat_lifespan_policy` | The requested life is longer than the organisation's maximum |
| `ado_pat_consent_needed` | The connection does not carry the token permissions; an administrator must grant consent |
| `ado_pat_mint_refused` | Azure DevOps refused the create for another reason; the message carries its answer |
| `ado_pat_needs_console_app` | The row does not name Wardyn's own sign-in app, or that app has no client secret |

## Your own token (`own_pat`)

- Where Entra sign-in is not available, a person pastes in a PAT they created in Azure DevOps.
- The console's dialog names the organisation, the scopes to tick on Azure DevOps' token page (derived from the row's ceiling, one level per area, in Azure DevOps' own wording) and asks for the token and the date it expires.
- `PUT /api/v1/me/scm/azure-devops/token` takes `org`, `token` and `expires_on`; `DELETE` removes Wardyn's copy.
- Before storing it, in this order, Wardyn:
  - refuses an expiry that is not after today or is beyond `pat_max_days` (1 to 90, 30 by default):
    - Azure DevOps makes a PAT inactive after 90 days without a sign-in for organisations backed by Entra,
    - so a longer expiry would promise what Azure DevOps will not keep;
  - asks Azure DevOps (`connectionData`, with the token itself) whether it accepts the token for this organisation, and refuses one it does not accept: "Azure DevOps didn't accept this token.";
  - checks whose it is.
    - Where Wardyn holds the person's Entra object id (from their Entra sign-in, or a person set up by object id; a session from before the upgrade has none) and the token carries `vso.graph`,
      - Wardyn asks Azure DevOps' Graph API who owns the token and binds it when the owner's `originId` is that object id,
      - whatever email the account shows.
    - Otherwise, or when Graph refuses the token, the account Azure DevOps names for the token must match the email of the person's own sign-in.
    - Another account's token is refused, and the other account is never named: "This token belongs to a different Azure DevOps account than yours."
    - A sign-in with no email address cannot be matched and is refused too.
- The scopes the dialog asks the person to tick include **Graph (Read)** (`vso.graph`), which the bind by object id uses; a token without it is still accepted, and is matched by name.
- The pasted token's `vso.graph` is wider than the row's ceiling: it reads the organisation's users, and the `identity_read` capability that covers that read is not in the default profile.
- Wardyn makes the one Graph lookup itself, at paste time; the proxy holds every run to the row's ceiling and the run's own capabilities, so a run never gets that read from the token.
- Where the sign-in carries an Entra object id, the owner's `originId` is compared with that id alone; the person's stored id is used only when the sign-in has none.
- The `ado_pat.own.store` audit row says which basis bound the token (`bound_by`: `object_id` or `name`), never the id.
- The token is stored sealed in the person's own namespace, readable only by them, with no fallback to an administrator's or another person's copy.
- Wardyn cannot read a pasted token's scopes or its expiry, so it trusts the date the person entered, and stops using the token from the start of that day (UTC).
- The proxy's request check holds the run's capabilities, as in every other mode.
- **A token Azure DevOps refuses before its expiry** is noted, not stopped.
  - When the proxy has to ask for the token again because Azure DevOps answered it with a 401 and the date the person entered is still ahead,
    - Wardyn asks Azure DevOps once whether it still accepts the token (the check a paste runs);
    - only if it does not, Wardyn stamps the stored token once (`refused_at` on `GET /api/v1/me/scm-access`, which still reads `live`) and audits it once.
  - A 401 answers a revoked token, an expired one and a missing scope alike, so Wardyn keeps using the token until its date; adding a new token clears the stamp.
- **Wardyn cannot revoke a pasted PAT.**
  - `DELETE` removes only Wardyn's copy; only the person can revoke it, in Azure DevOps.
  - The Settings card reads *Expires in N days* for the last seven days, and *Expired* after the date; both deep-link to `https://dev.azure.com/<org>/_usersSettings/tokens`.
  - The proxy injects the token as Basic, under the same organisation pin, capability and content checks as any other credential.
- **Removing a token after your access was withdrawn.**
  - `DELETE` works whenever you still hold a token for an Azure DevOps row at that address, even if an administrator has since disabled the row, denied it to you, or switched it away from your own token (Server rows included).
  - Adding a token (`PUT`) and every use of one stay refused for such a row.
  - The account card offers *Remove from Wardyn* on live, expiring, refused and expired tokens.
  - Neither the card nor `DELETE` revokes the token in Azure DevOps.
  - Runs already using it keep it for up to 10 minutes; revoke it in Azure DevOps to stop them now.
  - The bound is the stored-key lease (`storedKeyTTL`, 10 minutes), or the date you entered when that is sooner.
  - A run on a grant that waits for approval does not refresh its lease, so it keeps the token until that date.
- **A launch with no token is refused** ("You are not connected to Azure DevOps — connect and start the run again"),
  - **and so is one with an expired token:**
    - "Your runs can't reach Azure DevOps until you add a new token."
- **A token that expires mid-run** holds the run's next Azure DevOps request on the Azure DevOps sign-in request until the person adds a new token, which answers it.
- A token stored for one organisation is not used for another.
- Storing and removing are audited as `ado_pat.own.store` and `ado_pat.own.delete`; a refusal of another account's token is `ado_pat.own.store` with outcome `failure` and `reason: identity_mismatch`, and Azure DevOps refusing a stored token before its expiry is the same action with `reason: upstream_refused`.
- None carries the token, and none names the other account.

## Upgrading

- Azure DevOps rows stop accepting shared credentials, and per-run tokens need the Entra changes above.
- In order:

1. Make the Entra and Azure DevOps changes in [For per-run tokens](#for-per-run-tokens-minted_pat) (steps 1 to 6).
   - This is the "Before you upgrade: Entra changes" block in the release notes.
   - A deployment that stays on Entra sign-in (`bearer`) needs none of it, and must **not** add the two token permissions.
2. Upgrade Wardyn.
   - Migration `0103_retire_ado_shared_credentials` rewrites every stored Azure DevOps row that named a shared lane or none, and at first start Wardyn **deletes the shared credentials, irreversibly**:
     - `git-pat-<host>`, `ssh-key-<host>` and `known-hosts-<host>` for every Azure DevOps host (`dev.azure.com`, `ssh.dev.azure.com`, `vs-ssh.visualstudio.com`, every host an Azure DevOps row names and every `*.visualstudio.com` entry in `scm_hosts`), in the operator's namespace and in every person's namespace.
       - People could store their own copies under those names, and a personal copy is read before the operator's.
       - `<host>` is the host with each run of characters other than letters and digits turned into one `-` (`git-pat-dev-azure-com`, `ssh-key-ssh-dev-azure-com`).
     - It runs **once**.
       - A marker in the database makes the sweep one-shot, so a token a person stores under one of those names afterwards is never swept.
       - A store that cannot answer refuses to start, rather than leave a retired credential in place.
     - Typed secrets are write-only, so they cannot be exported.
       - Keep your own copy first if you might roll back.
     - Each namespace that held any is audited once as `ado_shared_credential.retire`, listing names and no values.
     - **Not deleted:** a token, key or known-hosts secret stored under any other name (one a policy's `secret_name` points at, for example), which you remove yourself;
       - and any name whose host a GitHub or other non-Azure DevOps row also names (or that slugs to the same name, or `github.com`),
       - which is skipped and logged as a warning, because it may be that forge's own credential.
       - Names that hold a pasted PAT or a stored connection are distinct and are never touched.
3. Rows come back rewritten.
   - A row that already has the `entra` lane keeps it, stays enabled, and only loses `pat` and `ssh`.
   - Any other row is **turned off**:
     - a row on `dev.azure.com` or `*.visualstudio.com` becomes an `entra` row in `own_pat` mode with a read-only ceiling (`project_read`, `code_read`),
     - and a row for any other host becomes a `pat` row with `credential_source: per_user` and no `entra` block.
   - **Clones from a turned-off row's organisation fail with a reason that names the row until an administrator acts.**
   - Its hosts are withdrawn from `effective_scm_hosts` and from run egress, and `GET /site-config` lists each under `withheld_scm_hosts` with the row that withholds it, but only when no enabled row also names the same host.
   - With several organisations on `dev.azure.com`, one off and another on, the host stays effective and in egress, `withheld_scm_hosts` is empty, and only the launch into the off organisation is refused.
   - The setup checklist carries a non-blocking warning (`ado_rows_off`) until the row is turned on.
4. Open **Settings → Workspace providers → Azure DevOps**, choose how people connect, follow the [setup order](#for-per-run-tokens-minted_pat) (enable, sign in, **Check organisation settings**), and turn the row on.

- After the upgrade, a run reads a stored git token for an Azure DevOps host from its owner's own row only
  - (a person with no token of their own is refused at launch, for every `dev.azure.com`, `*.dev.azure.com` and `*.visualstudio.com` address whether or not a row names it),
  - an `ssh_key` grant for one is dropped with a warning,
  - and the operator can no longer store a secret under a retired shared name (`PUT /secrets` answers `400`, also for the name of any `<org>.visualstudio.com` address no row names).
- GitHub and GitLab rows are unchanged.

## Audit

- Every row below is recorded without the token value.

| Action | When |
|---|---|
| `ado_pat.connect` | A person's sign-in on a `minted_pat` row was captured, so it can now create tokens in their name |
| `ado_pat.disconnect` | A person disconnected: their live tokens were revoked first, then their stored sign-in deleted |
| `ado_pat.mint` | A run's PAT is created; the reason is dispatch, renewal, widen, upstream_401, resume or restart |
| `ado_pat.mint.denied` | A create was refused; the row carries the refusal reason |
| `ado_pat.revoke` | A PAT is revoked; the reason is run_end, kill, pause, drift, upstream_401, disconnect, offboarding, sweep or unrecorded |
| `ado_pat.revoke.failed` | A revoke failed, so the PAT stands until it expires (or a canary must be revoked by hand) |
| `ado_pat.org_check` | The organisation-settings check ran |
| `ado_bearer.refused_mint_scopes` | A `bearer` row refused to inject a token that carries a token permission, or that reported no granted scope |
| `ado_pat.own.store`, `ado_pat.own.delete` | A pasted PAT was stored or removed; a refusal (rejected, or another account's) is the `failure` outcome of the first |
| `ado_shared_credential.retire` | The upgrade deleted a namespace's shared credentials |
| `run.ado_lane.skip` | A run that names an Azure DevOps repository started without the per-person credential; `reason` is the code, `detail` the sentence (outcome `denied`) |

- [AUDIT-ACTIONS.md](AUDIT-ACTIONS.md) has each action's fields.
- Azure DevOps has its own audit events for the organisation: `Token.PatCreateEvent`, `Token.PatRevokeEvent`, `Token.PatExpiredEvent` and the others.
- Token use is not logged there.

## Capabilities

- The capability ceiling is expressed in Azure DevOps' own terms — one read per area, then that area's write and admin rows, following Azure DevOps' read → write → manage ladder — not raw `vso.*` scopes.
- The row above grants some subset of these, and a run can never be handed one the ceiling does not list.
- The Wardyn boundary, and a restriction, can cap these for every run they bind ([boundary.md](operations/boundary.md#source-control-capabilities)).
- **High risk** marks a capability that reaches past the one run: the organisation's rules, other people's work, identities, or credentials.

| Area | Capability | What it allows |
|---|---|---|
| Repos | `code_read` | Clone, fetch and browse repositories, commits, branches, pull requests and branch policies; search code |
| Repos | `code_write` | Push commits, and create or move a ref: push under `refs/heads/wardyn/<run-id>/` (or any branch when the policy sets `git_push_any_branch`) — see [How pushes work](#how-pushes-work). Opening a pull request is `pr_create`, not this |
| Repos | `pr_create` | Open, update, comment on, label and abandon a pull request; linking a work item can satisfy the "Check for linked work items" branch policy |
| Repos | `pr_vote` (High risk) | Vote, add or remove reviewers, post pull-request statuses and resolve comment threads: each can count toward a branch policy |
| Repos | `pr_complete` | Complete or auto-complete a pull request, without bypassing a policy |
| Repos | `pr` | All three; accepted in every list, never returned by a check |
| Repos | `policy_admin` (High risk) | Create, change or delete branch policies — required reviewers, build validation, merge strategy |
| Repos | `policy_bypass` (High risk) | Complete a pull request with `bypassPolicy` — without its required reviewers or checks. Nothing else needs it |
| Repos | `repo_admin` (High risk) | Create, rename, import into, or delete a repository |
| Boards | `work_read` | Read work items, queries, boards, backlogs, areas and iterations; run queries and search work items |
| Boards | `work_write` | Create and update work items — their fields, comments, links and attachments — and saved queries |
| Boards | `work_admin` (High risk) | Delete, restore or permanently destroy work items, and change area and iteration paths, fields and tags |
| Wiki | `wiki_read` | Read wiki pages, their history and attachments; search wikis |
| Wiki | `wiki_write` | Create, edit and delete wiki pages |
| Pipelines | `build_read` | Read pipelines, runs, builds, logs and artifacts |
| Pipelines | `build_execute` | Queue a pipeline run, cancel it, or update a build's properties |
| Pipelines | `build_admin` (High risk) | Create, change or delete a pipeline definition |
| Pipelines | `release_read` | Read classic release pipelines, releases and their stages |
| Pipelines | `release_execute` | Create a release, deploy it to a stage, or delete a release |
| Pipelines | `release_admin` (High risk) | Create, change or delete a release pipeline, and answer release approvals |
| Pipelines | `serviceendpoint_read` | Read service connection names, types and settings |
| Pipelines | `serviceendpoint_admin` (High risk) | Create or change a service connection, including the cloud credential it holds |
| Pipelines | `library_read` | Read variable groups and secure-file details |
| Artifacts | `packaging_read` | List feeds, and download or restore packages |
| Artifacts | `packaging_write` | Publish, promote, deprecate or unlist a package version |
| Artifacts | `packaging_manage` (High risk) | Delete or unpublish package versions, and create, change or delete feeds, views and their permissions |
| Test Plans | `test_read` | Read test plans, suites, cases, runs and results |
| Organization | `project_read` | Read projects, teams and the signed-in person's own profile |
| Organization | `identity_read` | Read the organisation's users, groups, memberships and licences, and directory identities |
| Organization | `project_admin` (High risk) | Create, rename, change or delete a project or a team |
| Organization | `security_admin` (High risk) | Change who can do what across the whole organisation — permissions, groups, directory identities |

- To stop an agent approving pull requests, leave `pr_vote` out of the provider's ceiling or default profile and name `pr_create` in place of `pr`; inside the ceiling a vote is held for the person.
- `identity_read` also covers the identity picker's search (`POST /<org>/_apis/IdentityPicker/Identities`), which Azure DevOps clients use to find a person by name, for example to add them to a pull request. Only that exact request is a read: a project-level path, anything after `Identities`, a read of the picker, or any other method is handled as before and is refused.

- **Discovery needs no capability of its own.**
- Azure DevOps' API discovery — the `OPTIONS` location call its SDKs and CLI make first, `connectionData` and `resourceAreas` — returns route templates, not organisation data, and is allowed to any run holding at least one capability.
- No list names it.
- A handful of Azure DevOps surfaces are never reachable through this lane at all, ceiling or no ceiling:
  - the token APIs (creating, listing, updating or revoking personal access tokens),
  - managing service hooks,
  - and installing or removing extensions.
- Widening the ceiling does not open them.
- A sandbox cannot create itself a second credential whatever credential its run carries.
- **A request beyond what the run holds follows its `first_use_approval`.**
  - `always_deny` (the default): refused, `403`.
  - `deny_with_review`: this attempt is refused (`403`), a request is raised, and a retry passes once a person approves.
  - `wait_for_review`: held (`423` `capability_pending`) until a person answers.
  - Above the row's ceiling, in any mode: refused, `403` `capability_above_ceiling`.
- A member's run takes the stricter of its own `first_use_approval` and its unit's.
  - A run that asks for `wait_for_review` under a unit set to `deny_with_review` runs as `deny_with_review`, and Review lists the change.
  - An admin's own run setting is honoured as given.
- A person (or an admin) sees a raised request in the Wardyn UI and answers
  - **allow once** — this one request only —
  - or **allow for this run** — the capability joins what the rest of the run may do without asking again.
- Either way, an answer cannot reach past the row's capability ceiling, not even an admin's approval in the moment.

### How pushes work

- A push is checked the same way whichever door it takes:
  - a `git push` through Wardyn's git broker, or a REST call that creates or moves a ref —
    - `pushes`; `refs` (Update Refs names its refs in the body, Update Ref its one ref in `?filter=`);
    - `annotatedtags` (the tag its `name` creates);
    - and `cherrypicks`/`reverts` (the branch their `generatedRefName` creates).
- A ref move whose ref Wardyn cannot read is refused as one that *"names no ref Wardyn can check"*; a fork sync, which may name no ref at all, is not available through this lane.
- **By default a run pushes only to its own branch namespace**, `refs/heads/wardyn/<run-id>/…`, which needs `code_write`.
  - Every other ref — any other branch, and any tag — is outside this run's own branch and is refused, whatever capabilities the run holds; no approval lifts it.
  - This is Wardyn's own rule for the run, as on the GitHub App lane, not a reading of the organisation's branch policies, which Wardyn never consults.
  - The refusal says so: *"this run may push only to its own branch (wardyn/<run-id>/…). Pushing to other branches needs a policy with git_push_any_branch: true."*
- **With `git_push_any_branch: true` on the run's policy, a push to any branch needs `code_write` only.**
  - Wardyn forwards it with the person's own credential, and Azure DevOps' branch policies and permissions decide: a protected `main` still rejects someone who lacks the permission to push to it.
  - Each such git push is recorded as `brokered:git:branch-ns-off`, as on the GitHub lanes; a REST ref move outside the run's branch keeps its `brokered:ado` row and, once forwarded, adds a `brokered:git:branch-ns-off` row beside it (see [POLICIES.md](POLICIES.md#git_push_any_branch-the-per-run-opt-out)).
- **`policy_bypass` is only a pull request completed with `completionOptions.bypassPolicy: true`**, the one request whose body asks Azure DevOps to skip its own policies.
  - The switch does not touch it.
  - A held push outside this run's own branch (switch on, `code_write` not yet granted) is shown to the approver as *"Outside this run's own branch"*.
- **An agent that must push its work and open a pull request needs `code_write` and `pr_create` (and `pr_complete` if it completes its own pull request)** in the run's `azure_devops_capabilities`; an unattended run has nobody to approve either later.
- **`push_rules` read what a `git push` leaves out through the Git REST API**, version 7.1, with the run's own credential: see [`require_review_paths`](POLICIES.md#push_rules--pushrulesspec). A push whose paths cannot be worked out is held or refused, and says so.
- **A push that removes a file at a review path is not held.** That means deleting it, renaming it out, or replacing a directory or parent at or above the pattern with a file. That is true on every forge: Azure DevOps' own branch policy is what protects that file.
- **A review-path match on an unattended run stays refused and cannot be approved later.** Git prints what to do: remove those paths, or run the task interactively.
- **Pipelines.** A push or pull request can start a pipeline. See [Keep run branches from starting pipelines](operations/ci-trigger-guard.md).

## A template for contributing to a repository

A `coverage: partial` run template saves the parts of an Azure DevOps contribution that do not change and leaves the repository to the person who launches it. It is kept in the repository as [`examples/templates/ado-contribute-partial.yaml`](../examples/templates/ado-contribute-partial.yaml); a test imports that file through the template door, and checks that this copy matches it.

```yaml
api_version: wardyn/v1
kind: RunTemplate
name: contribute-to-azure-devops-repo
description: Push a branch to an Azure DevOps repository and open a pull request. The repository is chosen at launch.
coverage: partial
intent:
  interactive: false
  task_mode: harness
  agent: claude-code
  inline_policy:
    allowed_domains:
      - dev.azure.com
    azure_devops_capabilities:
      - code_read
      - code_write
      - pr_create
needs_setup:
  - field: workspaces
    reason: Pick the Azure DevOps repository to contribute to (for example the contoso organisation's example-service repository).
  - field: task
    reason: Write what the agent should change, for example the work item or bug to fix.
```

- The organisation, project and repository names are placeholders. The template carries none; the person picks the repository at launch.
- It is `partial` because a full template must attach a repository or drive, or say there are none (`template_coverage_invalid` otherwise). A partial template lists what is left under `needs_setup`, each entry a `field` and a `reason`, and a field listed there is not also in the intent.
- An autonomous agent task that must push and open a pull request needs `azure_devops_capabilities` with `code_write` and `pr_create` (and `pr_complete` if it completes its own pull request): nobody is there to approve either later. See [Capabilities](#capabilities).
- The capabilities are a request. The row's ceiling still applies, and a run is never handed one the ceiling does not list.
- To check it without storing anything, run `wardyn template import --kind RunTemplate ado-contribute-partial.yaml`. To keep it, save it with `wardyn template save ado-contribute-partial.yaml --scope person`. A shared template holds references, never credentials.
- At launch the person picks the repository (`workspaces`) and writes the task, then reviews the run as for any other. See [New Run](NEW-RUN.md).

## Request flow

<picture><source media="(prefers-color-scheme: dark)" srcset="img/ado-request-flow-dark.svg"><img src="img/ado-request-flow.svg" alt="An Azure DevOps request: forwarded with the credential when the run holds the capability, held under wait_for_review, refused under deny_with_review, always_deny and above the ceiling."></picture>

## Two layers of enforcement

Two things bound what a run can do:

1. **The credential, enforced by Azure DevOps and Entra.** What it holds depends on the mode.
   - In `minted_pat` mode it is the run's PAT: organisation-only, and only the scopes of the run's capabilities.
     - Azure DevOps refuses anything outside them, whatever the proxy allowed.
     - What Azure DevOps also enforces is the person's own access: a repository they can't read, or a branch policy they can't bypass, is refused by Azure DevOps whatever Wardyn allowed.
   - In `bearer` mode it is the Entra access token, which carries every `vso.*` scope the person has consented to for Azure DevOps, whatever subset the row's ceiling maps to.
     - Entra returns every scope granted for the resource, so one app cannot obtain a narrower token per run.
     - It can be broader than the ceiling or the run's capabilities.
     - To keep that token from ever being able to create tokens,
       - a `bearer` row refuses to inject one whose grant names `vso.pats`, `vso.pats_manage`, `vso.tokens`, `vso.tokenadministration` or `user_impersonation`:
       - that is why the app must not hold them in this mode.
   - In `own_pat` mode it is whatever scopes the person gave the PAT.
2. **The request check, enforced by Wardyn's proxy**, in front of the credential in every mode.
   - This is what holds a run to the row's ceiling and to the capabilities the run was granted:
     - it pins the organisation (a bearer carries no organisation claim, and a PAT is organisation-scoped but the pin is checked regardless),
     - classifies every request by what it actually does,
     - applies the run's own-branch rule to every ref it moves,
     - and holds or refuses anything that doesn't match what was granted or already approved.
   - It also refuses the token APIs to every sandbox, whatever credential rides, so a run cannot create itself a credential.
   - It is the only layer that can express "contribute, but not administer":
     - `vso.code_write` — the scope an ordinary contributor needs to push — is also what Azure DevOps requires to edit branch policies and to complete a pull request with a policy bypass,
     - which is how `policy_bypass` and `policy_admin` end up as their own capabilities
     - even though Azure DevOps has no scope that separates them from `code_write`.

> [!IMPORTANT]
> **The residual, stated plainly.**
> - Wardyn's classifier recognizes the Azure DevOps REST routes it has been taught.
> - A request against a route it does not recognize is refused rather than guessed at — it does not fall back to whatever the token's scope would technically allow.
> - That means a new Azure DevOps REST API, or a materially reshaped existing one, can require a Wardyn update before a run can use it.
> - A refused unrecognized request costs a support ticket. One classified wrongly in the permissive direction is a bypass.

## Why not device-code sign-in

- Wardyn's Azure DevOps sign-in is an ordinary browser redirect, never the device-code flow.

Two reasons:

- **Microsoft's own Conditional Access guidance recommends blocking device-code sign-in** by default across an estate, precisely because it is a favored phishing vector
  - the flow gives an attacker a code to relay to a real user with no way for that user to see what they are actually approving.
- **A device code cannot be bound to the Wardyn session that requests it.**
  - The identity binding this lane relies on ties the Azure DevOps capture to the same browser session that is already signed in to Wardyn
    - (so a sign-in provably belongs to the person driving it,
    - not to whoever happened to redeem a code).
  - A device code is entered on a separate, out-of-band device with no such session to bind to.

## Conditional Access and token lifetime

- Wardyn holds a refresh token per person, not a live session.
- Entra refresh tokens last 90 days and are replaced each time they are used.
- A confidential client's refresh token survives a password change;
  - it is ended by the person or an administrator revoking all refresh tokens, and by an administrator resetting the password in the Entra or Microsoft 365 admin center.
- On a confidential client, Entra defers sign-in frequency enforcement on non-interactive sign-ins until the next interactive sign-in.

What the refresh token is redeemed for depends on the mode:

- **`minted_pat`:** an access token, only at the moments Wardyn creates or revokes a PAT: launch, widening, renewal, a refused token's replacement, resume, a restart, every revoke, and the organisation check.
  - The PAT itself is not a sign-in and is not subject to Conditional Access once created.
- **`bearer`:** the access token injected on the wire.
  - It is short-lived, on the order of an hour, up to about ninety minutes,
    - and Wardyn's control plane renews it when a run's proxy starts and again as it nears expiry, without the person doing anything, for as long as the refresh token keeps redeeming.
  - Wardyn reuses one redeemed token across a run's hosts and resolves.
    - A resolve served from that cache reads no stored sign-in, so it writes only the injected token's `secret.read` row (no `ado-refresh` read); every redemption that fills it reads the sign-in and records `secret.read` with purpose `ado-refresh`.
    - A cached token is served for at most one hour after its redemption, and never within ten minutes of its expiry.
    - It is dropped when the person disconnects, when their credentials are erased, when the authority refuses the sign-in, and when the stored sign-in is replaced.

When a redemption is refused — the refresh token has been revoked or has expired, or a Conditional Access policy requires the person to sign in interactively — what happens depends on when:

- **While a run is working**, the request that needed the credential is held, and the person is asked to sign in to Azure DevOps again.
  - Signing in — through the Wardyn sign-in or the separate Azure DevOps connection — answers it, and the held request goes through.
  - Nothing is substituted.
  - If nobody signs in before the hold's time runs out (`WARDYN_CREDENTIAL_REAUTH_TIMEOUT`, ten minutes by default), the request is refused, and the run's next Azure DevOps request goes through once the person has signed in.
  - In `minted_pat` mode this arises only when a request needs a new token (after a resume, a restart, a widening or a refused token), since a working one needs no redemption;
    - a renewal that failed leaves the current PAT running until it expires.
- **When a run starts**, there is no request to hold yet, so the run fails, with a reason that says to sign in to Azure DevOps again.
  - The refusal is also recorded against the person's stored sign-in, so Settings and Getting started show the connection as ended and the next launch asks them to connect before it starts.
- Revoking someone's Entra sessions therefore ends their Wardyn access at the next redemption, not immediately.
- In `minted_pat` mode it does not end a PAT already created:
  - that lives until the run ends or it expires, and if the refresh token is dead Wardyn cannot revoke it (see [How a run's token lives](#how-a-runs-token-lives-minted_pat)).

## What bounds a token-creating credential

- In `minted_pat` mode the stored refresh token can create PATs, not only read.
- That is more power than the `bearer` lane's stored token, so be exact about what limits it.

> [!WARNING]
> **What a token that can create PATs can do.**
> It can create a PAT naming **any** `vso.*` scope the person holds.
> Azure DevOps' "Restrict full-scoped PAT creation" policy does **not** bound that: it only requires new PATs to name a specific, custom-defined set of scopes, and that set may name every scope.
> Wardyn's own create refuses scopes outside the row's ceiling, and that binds Wardyn, not an attacker holding the credential.

**What bounds it:**

1. **The app's client secret.** Minted mode requires a confidential app and the row must name Wardyn's own sign-in app, so the stored refresh token cannot be redeemed without a secret wardynd holds. A row that fails this is refused when it is saved, is left unusable at start, and its redemption is refused.
2. **The organisation's "Enforce maximum PAT lifespan" policy**, which caps how long any PAT created this way lives. **Check organisation settings** verifies it is on.
3. **The refresh token's revocability** (see above).

**Residuals, stated plainly:**

- A compromised wardynd store **plus** the app's client secret gives one token-creating credential per connected person.
  - Each is bounded only by that person's own permissions and the lifespan policy: up to a year if that policy is off.
- **Connecting is signing in.**
  - After admin consent, every person who signs in to the console has a refresh token captured that can create tokens, whether or not they ever launch on Azure DevOps.
  - Disconnecting removes it until the person's next sign-in captures it again; offboarding removes it.
- **One secret guards both sign-in and token creation.**
  - `WARDYN_DIRECTORY_CLIENT_SECRET` defaults to it, so a leak of the secret plus the store yields token creation.
  - Rotate it and keep it in a secret manager.
  - If your security review wants sign-in and token creation behind different secrets, that needs a separate app registration, which Wardyn does not build today.
- Entra's sign-in logs do not separate a token-creating redemption from a sign-in, since it is the same app.
- **A run can hold several live tokens** until each one's expiry: renewal and widening leave the older token in place, because a host may still hold it.
  - Each is no wider than the newest, and all are revoked when the run ends, pauses or drifts.
- A PAT can outlive a failed revoke by at most `pat_max_hours`.
- A one-time approval widens the run's PAT for the rest of the run, never past the ceiling.
- **The `bearer` refusal depends on Entra reporting the granted scopes.**
  - A `bearer` row refuses to inject a token whose granted scopes name a token permission, and also one whose grant reported no scope at all, because Entra's `scope` field is optional and an empty one proves nothing.
  - It fails closed (`mint_scopes`, `scope_unknown`).
- A pasted PAT (`own_pat`) cannot be revoked by Wardyn.
- The upgrade's deletion of the shared credentials is irreversible.
- **Incident runbook, if you suspect the store and the secret are both exposed:**
  1. rotate the app's client secret,
  2. revoke every connected person's refresh tokens in Entra (**Revoke sessions**, or `revokeSignInSessions` through Graph),
  3. then revoke any PAT that remains through the Token Administration API.
- The [threat model](../threatmodel/THREAT-MODEL.md) records the same residuals.
- **Compared with a shared PAT**, which this replaces: the shared PAT was one credential for one broad account, up to a year, usable with no secret.
- Per-person minting has the same breadth as the bearer lane (one credential per connected person) and much less depth than the shared PAT.
- Tools that accept only Basic authentication with a personal access token work unchanged in every mode: the sandbox holds an inert placeholder, and the proxy replaces the credential on the way out.

## Azure DevOps Server

- Per-run tokens and Entra sign-in are for Azure DevOps Services (`dev.azure.com` / `*.visualstudio.com`) only.
- A self-hosted Azure DevOps Server does not accept Microsoft Entra tokens; Microsoft limits OAuth 2.0 to Azure DevOps Services.
- A Server organisation uses the `pat` lane with `credential_source: per_user` and no `entra` block:
  - each person pastes their own PAT, as in [Your own token](#your-own-token-own_pat), and a shared administrator PAT is no longer an option on a Server row either.

What differs:

- **The address names the collection.**
  - `https://host/DefaultCollection`, or `https://host/tfs/DefaultCollection` under a virtual directory: one or two path segments, on the default port.
  - The collection is the organisation Wardyn pins git to and where the token's identity check asks.
  - A row naming only the host, or a deeper path, is not served, because a pin of the whole server would pin nothing.
- **Git only** (the console says "Git only. Azure DevOps Server has no Entra sign-in.").
  - No REST route to a Server host is opened, and the proxy refuses a tunnel to it.
  - The token rides one door, the proxy's git broker, which adds it as Basic and holds git to the collection pin, the capability check, the run's branch rule and the content rules.
- **A Server run holds `code_read` and `code_write`, and nothing widens it.**
  - A push is still confined to the run's own branch (`refs/heads/wardyn/<run-id>/…`) unless its policy sets `git_push_any_branch`.
  - The set is not narrowable per row, the same reach as the shared token it replaces.
- **Identity is matched on the sign-in email against the account's `Account` or `Mail`.**
  - Azure DevOps Server takes the token's owner from `connectionData`, where `Account` is the sign-in name (`DOMAIN\user` on Server) and `Mail` the account's email where the directory has one.
  - Wardyn accepts the token when either equals the email of the person's Wardyn sign-in.
  - Active Directory does not enforce that mail addresses are unique,
    - so two accounts can share one;
    - a local or workgroup account with no `Mail` and a sign-in name that is not an email is refused ("This token belongs to a different Azure DevOps account than yours.").
- **Expiry** is capped at 30 days: a Server row has no `pat_max_days` to change, so it reads the default.
- The stored PAT is readable only by its owner, and Wardyn cannot revoke it.

## Troubleshooting

| What you see | Why | What to do |
|---|---|---|
| Sign-in fails with `AADSTS700025` | Wardyn sent its client secret for a redirect that is registered on a public-client platform | Under **Authentication**, move the console redirect URI (`WARDYN_OIDC_REDIRECT_URL`) to the **Web** platform; keep the secret |
| `ado_pat_needs_console_app`: "Per-run tokens need this row to use Wardyn's own sign-in app, and that app to have a client secret." | The `minted_pat` row names another app, or `WARDYN_OIDC_CLIENT_SECRET` is unset | Name Wardyn's own app on the row and set the secret, or choose another way to connect |
| `ado_pat_consent_needed`, or a Settings card reading *permissions missing* | The person's connection does not carry `vso.pats` and `vso.pats_manage` | Add both to the app, grant admin consent, then have the person sign in to Wardyn again |
| A person sees *not connected*, or the organisation check says so | No connection was captured: the row was off when they signed in, or consent was missing | With the row on, sign in to Wardyn again (or use **Connect Azure DevOps** in Settings) |
| `ado_pat_policy_blocked` | The organisation restricts who may create PATs | Add the person, or their group, to the allow list under **Policies → Restrict personal access token (PAT) creation** |
| `ado_pat_lifespan_policy` | The row's longest token life is above the organisation's maximum | Lower **Longest token life**; **Check organisation settings** names the limit it saw |
| A run on a `bearer` row is refused with `mint_scopes` or `scope_unknown` (audit `ado_bearer.refused_mint_scopes`) | The app holds a token permission, or Entra reported no granted scope | Remove `vso.pats` and `vso.pats_manage` from that app, or move the row to `minted_pat`; people sign in again |
| Clones from an organisation fail after the upgrade | The upgrade turned its row off; the refusal names the row. `GET /site-config` also lists its host under `withheld_scm_hosts`, unless an enabled row names the same host (several organisations on `dev.azure.com`), when the list is empty | Choose how people connect and turn the row on ([Upgrading](#upgrading)) |
| `ado_own_pat_identity_mismatch` on a pasted token | The token belongs to another account, or the person's sign-in has no email to match | Create the token while signed in to Azure DevOps as yourself; a sign-in with no email can't be matched |
| `ado_own_pat_request_refused`: "Azure DevOps refused Wardyn's request, not your token. Ask your admin to report this." | Azure DevOps answered the identity check with a `400`: it refused the request itself, so nothing is known about the token and nothing was stored | Report it with the time and the organisation; the person's token is not the problem and needs no change |
| *This run was not given an Azure DevOps credential* (audit `run.ado_lane.skip`) | The sentence and the row's `reason` say why: no person started the run, no row with the lane admits the address, the address names no organisation, or settings could not be read | Start the run as a person, or fix the row or the address |
| `reason` `cross_repo_conflict` | The run's repositories span two organisations or rows, and one credential serves one | Use one run per organisation |
| `credential_host_collision` on an `api_key` grant for `pkgs.dev.azure.com` or `feeds.dev.azure.com` | The run's Azure DevOps credential already serves those hosts, now also when its only Azure DevOps repository is its own `repo` | Drop the `api_key` grant |
| A package redirect to those hosts is applied without its token | The run's Azure DevOps credential serves them | Nothing, unless the run declined the credential (above) |

---

- **What was measured, and what only your own organisation can confirm.**
- Everything above describes what Wardyn asks for and enforces;
  - whether Azure DevOps actually grants what was asked is a fact of your tenant, not something this document or Wardyn's test suite can promise on your behalf.

Measured on a test organisation on 2026-09-30, with a probe app registration holding only `vso.pats` and `vso.pats_manage` (see [LIVE-TESTS.md](LIVE-TESTS.md#personal-access-token-probe-ll2c)):

- Signed in as the test tenant's **administrator** account and, separately, as its **member** account, the token API listed PATs (200) and created a PAT with a multi-scope `scope` string, the scopes separated by a single space. The PAT's scope does not depend on the Entra token's scopes.
- A PAT created with `vso.code vso.project` read the project list over Basic (HTTP 200), and revoking it answered 204.
- "Restrict personal access token (PAT) creation" was off for these runs, and the tenant's full-scope and lifespan policies were left as they were.

Still yours to confirm:

- **Whether the members of your organisation can create tokens.** They may hold different rights than the test member did.
- **Whether "Restrict personal access token (PAT) creation" blocks creation through the API**, and in what shape. A refusal names the policy.
- **Which policies are on.**
  - Check organisation settings infers the lifespan policy from what Azure DevOps accepts;
    - it is not a read of the setting, and a tenant whose lifespan policy is on may answer the 364-day canary with `invalidValidTo` instead, which the check reports as unknown.
- **The granted scopes.** In `bearer` mode, check the granted-scope string on the audit row of the first sign-in against the ceiling you configured: no Microsoft documentation guarantees the exact contents of a narrowed-scope token response.
- **Whether an in-place update of a PAT would keep its value.** Wardyn never relies on it: a widened or renewed token is a new create.
- **Conditional Access.**
  - If your Entra tenant enforces additional policies (a compliant-device requirement, a login frequency policy, a location restriction), how they interact with a server-side refresh is something only a real sign-in against your tenant will tell you.
  - This document states how the common case behaves, not how every policy combination in your tenant will.
