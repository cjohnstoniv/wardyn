> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Egress list sources: keep a host list in a file

- A list source keeps one unit's or the boundary's `allowed_domains` or `denied_domains` from a file you already maintain, and refreshes it on an interval.
- A field a source keeps is read-only everywhere else. Units below it still narrow it as before.
- The database refuses every other write to that field too, including one from a replica of an older release still running during a rolling upgrade. Before a rollback, read [Rolling back](#rolling-back).
- The routes are under `/api/v1/governance/list-sources` ([docs/sdk.md](../sdk.md)); the audit rows are the `governance.list_source.*` and `governance.list_source_credential.*` actions in [docs/AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md).

## The file

- One entry per line: a host, `*.suffix`, or either with a port.
- `# text` after an entry is that entry's reason. A wildcard or shared host in an allowed list needs one.
- A line starting with `#` is a comment, and blank lines are skipped. A leading byte order mark is dropped.
- Entries are lower-cased and sorted. Reordering lines makes no new revision; changing a reason does.
- An empty list is a failure, never "allow nothing" or "deny nothing".
- An allowed list holds at most 256 entries and a denied list at most 1024. One entry more fails as `too_many_entries`.
- A write or an approval names that cap and line in its answer. A refresh records only the class and keeps the last good list.
- Earlier checks come first: a file over 256 KiB is `fetch_too_large`, and a NUL or invalid UTF-8 is `parse_invalid`.

```text
# Package mirrors for the build units
pypi.org
registry.npmjs.org:443
*.pkgs.example.com # every mirror under the company's package domain
```

## The three kinds

| Kind | Where the file lives | Credentials |
|---|---|---|
| `https` | Any https URL | None: the URL must be readable as it is |
| `github` | `repo` (`owner/name`), `path`, optional `ref` | The GitHub App, which needs access to that repository |
| `azure_devops` | An Azure DevOps provider row, the repository's https URL, `path`, optional branch | A personal access token stored as a version of the source |

## Azure DevOps tokens

- Create a token with **Code (Read)** only, for the one organisation, from an identity that can read only that repository.
- Enter the token's expiry date. Wardyn stops using the token at the start of that day (UTC). The console warns seven days before.
- The token reads that one file and nothing else. No run ever receives it, and it is masked in run output.
- Earlier releases reserve the token's stored name too, so a replica of one never lists, replaces, removes or hands out the token. It never removes the stored copy either: before you roll back, retire each token version (`DELETE /api/v1/governance/list-sources/{name}/credentials/{id}`) and wait about an hour, or revoke the token in Azure DevOps.
- With more than one replica, each replica masks a list token staged on another at its next mask pass that reads the token. A pass that cannot read the token retries at the next pass, which runs every minute. List tokens never enter runs or runners. Masking on every replica at once is planned for 0.11.1.
- A staged token nobody uses is retired after an hour. A retired token's stored copy is removed about an hour after it is retired. That assumes your secret store applies a write within an hour of Wardyn sending it.

To rotate a token before it expires:

1. Stage the new token: `POST /api/v1/governance/list-sources/{name}/credentials` with the token, its expiry and the same location. Wardyn reads the file with it first.
2. Activate it: `PUT /api/v1/governance/list-sources/{name}/credential` with its `credential_id`.
3. The old token stays in use until the activation, which retires it.

To move the source to another location, stage a token for the new location and name it in the source write. Until a held change applies, the approved location keeps its token.

## Fetch rules

- Every kind is fetched through the daemon's proxy, at most 256 KiB, within 10 seconds. An `https` or `azure_devops` fetch follows no redirect, and a `github` fetch follows one only within the GitHub API host.
- For `https` and `azure_devops` sources behind an upstream proxy, the daemon host must still resolve the list host itself, or the fetch fails as `fetch_failed`.
- For those two kinds, Wardyn sends the proxy's CONNECT to a checked IP address and verifies TLS against the list host name. The proxy must accept CONNECT to an IP address. One that refuses fails the fetch as `fetch_proxy_refused`. `github` sources use the GitHub App's own client.
- An Azure DevOps clone URL often starts `https://org@dev.azure.com/`. Drop the `org@` user part from `repo`: a repository URL with a user name is refused.
- For `https` and `azure_devops` sources, a private address is reached only through the site's internal hosts list. That includes an Azure DevOps Server on a private network. A `github` source's API host is checked only against the boundary's denied hosts.
- The boundary's denied hosts are never contacted.
- A write or an approval fetches the file before it commits. If a refresh or another write of the same file commits in between, even a failed or unchanged one, nothing is written, and a retry fetches the file again.
- That write answers `409` `governance_change_stale`. That approval answers `409` `list_source_fetch_failed` naming `source_changed`, and the change stays pending until it is approved again. A write that moves the source to another file or kind is not refused this way.

## Binding rules

- Only the security tier writes, binds or deletes a source.
- A source keeps one knob. A knob is kept by at most one source. The Default unit takes no source.
- A running run keeps the policy it started with; the next run gets the new list.
- A revive or an admin restart re-applies the run owner's current denies. It never widens the run, and it can refuse it.
- Binding a source to the boundary changes only that field; the boundary keeps its mode. In `no_limits` the field is a draft that binds no run, so set `hard_limits` to enforce it.
- An upgrade preserves the stored mode, whether the first boot's seed (`hard_limits`) or a mode an administrator set, `no_limits` included. A never-seeded, unwritten boundary defaults to `no_limits`. Read `GET /api/v1/governance/boundary` first.
- With `allow_all_egress: true`, the boundary refuses an `allowed_domains` list, and a `denied_domains` list leaves every other host open.
- Deleting a source leaves the last content in place, unbound, and retires every token stored for it.

## When a refresh fails

- The last good list stays in force, and the source records its failure class and since when.
- The console's `egress_list_sources` setup row shows each failing source with its class.
- `wardyn_egress_list_sources_failing` counts them; [monitoring.md](monitoring.md) has the alert rule to configure.
- One `governance.list_source.refresh` row is written on entering failure and one on recovery, and both reach every configured audit sink.

## Rolling back

- Migrations are forward-only, so an older release refuses to boot on a database this release migrated. The supported way back is the pre-upgrade dump ([Upgrades](../OPERATIONS.md#upgrades), [Restore them](../OPERATIONS.md#restore-them)).
- A restored dump predates list sources: it holds no source, binding or token row, and the database guard is not in it.
- The guard matters while the database stays migrated: for an older replica still running during a rolling upgrade, or an older release booted on it with the break-glass `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true` ([ENV.md](../ENV.md#wardyn_allow_unknown_migrations)). Such a release cannot unbind a field, its edits to a bound field fail, and nothing refreshes it.
- A token outlives either path wherever it is kept outside the database: in Azure DevOps, and in an external secret store.

To roll back:

1. While this release still serves, retire each Azure DevOps token version and wait out its grace, or revoke the token in Azure DevOps (see the credential section above).
2. Restore the pre-upgrade dump, then run the older release. This is the supported way.
3. Only to keep the migrated database instead (break-glass): first remove every binding while this release still serves. Delete each source, or write it with no bindings. A write fetches the list again, so write an Azure DevOps source this way only before step 1 retires its token. Either way each field keeps its last list and becomes editable by hand.
4. Check that `GET /api/v1/governance/list-sources` shows no bindings, then boot the older release with `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true`.
