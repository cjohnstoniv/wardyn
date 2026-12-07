# Changelog

All notable changes to Wardyn are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); Wardyn is **pre-alpha**
and does not yet follow semantic versioning (interfaces are not stable).

This file holds `[Unreleased]` and the newest released minor line. Older releases, newest first:
[0.10](docs/releases/0.10.md), [0.9](docs/releases/0.9.md), [0.8](docs/releases/0.8.md), [0.7](docs/releases/0.7.md),
[0.6](docs/releases/0.6.md), [0.5](docs/releases/0.5.md) and [0.4](docs/releases/0.4.md). **v0.3.1 and older live in
[CHANGELOG-ARCHIVE.md](CHANGELOG-ARCHIVE.md).**

## [Unreleased]

### Fixed

- `GET /approvals?decidable_by=me` answers a retryable `503` `deciders_unreadable` (with `Retry-After`) when the rules that say who decides cannot be read, where it answered `500`. The console keeps the last Waiting cards and says the list may be out of date until a read succeeds.
- A command over the SSH exec channel (`wardyn run exec`, `rsync`) into a Kubernetes task run whose agent has not started is refused, as `POST /runs/{id}/exec` already refuses it, instead of running in a container the agent does not share.
- An organisation component's plain config now replaces `GOTMPDIR`, `GOCACHE` and `GOMODCACHE` where dispatch set them, and puts its `MAVEN_OPTS` and `GRADLE_OPTS` options before dispatch's, so Wardyn's JVM proxy properties still win a conflict. A person's own saved or inline component still never changes a value dispatch set, and no component changes the proxy and trust variables, or a value already set for `GOPROXY` or `GOSUMDB` (an unset `GOPROXY` or `GOSUMDB` can still be supplied). The full agent image's login profile now keeps a Go cache path already set, so the three paths need the refreshed image; an older image's login shell still resets them.
- An organisation component's plain config may now set `npm_config_cache`, the one lower-case name a component's config accepts, and replaces the value dispatch set, as it does for the Go cache paths; a person's own saved or inline component still never does. The name applies to the run's agent, not to a local MCP server's sandbox, which refuses it when the component is saved. The custom component form in the console accepts it as a setting too. The full agent image's login profile keeps a value already set, so this needs the refreshed image too.
- On the Approvals screen, a request you were refused as not being one of its deciders now turns its Approve and Deny off and says so on the card, as the live approvals strip on a run page already did; the cards for held host calls and MCP calls name the deciders rule instead of the admin role. The Azure DevOps and held-push cards also turn their controls off, and send nothing, when the newest list marks a request as one you cannot decide.
- The run page's lifetime banner no longer keeps a failed Resume (for example `run_resume_in_progress`) after the run has resumed, been paused again or been lost; the failure is shown only while the pause it was sent for is still the run's current one. The run lifetime doc now says which pauses wake by themselves and which need an explicit Resume.
- After you sign out, a notification posted late by something the signed-in console had started (a save finishing, a request failing) no longer appears on the sign-in screen, where it could name the account that was just signed out. Notifications post nothing from the start of a sign-out until the next sign-in.
- A second click on Sign out while the first sign-out is still being confirmed is now ignored, so it can no longer reopen the window in which notices naming a person can post.
- The audit view now labels the `brokered:git:push-held-resend` decision "Push refused — resend it" instead of the generic "Brokered" label.
- On the Approvals screen, a Waiting on you list that was not read (the tab is off) is no longer treated as a landed read when deciding whether to explain a refused scope.
- On a Docker runner, a proxy stop that finishes after a revive replaced the proxy it stopped now leaves the revived proxy alone. Its decisions keep reaching the runner, it can still reach a laptop local model, and the runner no longer records it as stopped to the organisation or in a local containment receipt.

## [0.11.1-rc.1] — 2026-12-07

### Before you upgrade

- **A window on your own computer opens only onto a run on a runner a security admin marked `managed_device`.** With `features.local_window.enabled` on, `wardyn window` and the run page's open are now refused with `runner_trust_required` (422) on a runner whose trust class is `personal`, as a macOS VM already is. Mark the runner with `wardyn runner trust <runner> managed_device --reason '<why this device is trusted>'`, or watch the run's browser desktop. A window already open stays open if its runner's mark is later removed; only the next open is refused.
- Two redirects to one mirror origin (same host and port) with different `token_secret_ref` or `token_integration_ref` values are no longer merged silently: the later row is refused. It gets no mirror, no tool config and no token, and the earlier row keeps working. Find such rows by listing the site config's `egress_redirects` and looking for two token-bearing rows whose `to` has the same host and port but another token reference; each refusal also shows as a denied `run.artifact.redirect` audit row with `reason: credential_conflict`. Fix them by giving each feed its own origin, or by pointing both rows at the same token. Rows that already share one token are unaffected.
- **A third-party recording store must be able to erase a run, or wardynd will not start.** `recording.New` now refuses a store that does not implement `recording.RunDeleter` (a run's whole recording, in one call), with `recording_store_cannot_erase`, because a store that cannot erase would otherwise keep a recording the run's retention or erasure was meant to remove. The stores that ship with Wardyn (`fs`, `pg`) are not affected. A third-party store adds `DeleteRun(ctx context.Context, runID string) (int, error)` and passes the `erases_a_run_and_repeats_after_a_cancelled_attempt` conformance case before the upgrade.
- **Stop every 0.11.0 replica before the first replica of this release serves a resume of a repeating schedule.** An older replica's resume picks the next start from its own clock, so it can move a schedule past a start this release booked but has not yet recorded, and that booking is then never recorded on the schedule. This release's sweep also checks when the owner's authority was issued, so most of its decisions made before such a resume are not written, but it cannot rule them all out while an older replica serves resumes. The chart's `Recreate` strategy stops the old replicas first; on Compose, `docker compose up -d` replaces the single `wardynd` container.

### Security

- The agent-base, agent-codex-cli and agent-claude-code images now build on Node.js 24.23.0 (`node:24-trixie-slim`), which carries the fixes for seven HIGH Node.js CVEs present in 24.22.1, and on the base image's newer Debian trixie packages.

### Added

- **A token's kind in the token lists.** `GET /api/v1/tokens` and the token list answers now carry `kind` (`api`, `inbound`, `assistant`, `cli_access` or `cli_admin`; absent from a server that does not send it). `wardyn session list` and `wardyn service-identity token list` print a `KIND` column, and Settings, API tokens marks an assistant token with an "Assistant only" chip.
- **`wardyn run get` prints a recorded pause.** A running run with a recorded pause shows when and why it was recorded, in Wardyn's words, so a resume that failed before it cleared the pause no longer reads as an ordinary active run.
- **A `teams` approval-notification channel can authenticate with an Entra app (client credentials) to a Teams workflow limited to people in the organization**, for tenants that block anonymous workflows. Add an `entra` object (`tenant_id`, `client_id`, `client_secret`) to the channel; see [OPERATIONS, Approval notifications](docs/OPERATIONS.md#approval-notifications). Without `entra`, the channel keeps its existing authentication settings.
- **Settings → Approval notifications can send a marked test message to a configured channel** (`POST /api/v1/approval-notify/channels/{id}/test`, security tier, rate-limited per channel) and shows whether the endpoint accepted it. No destination becomes writable over the API; the test is audited as `approval.notify.test`.

### Changed

- The `post_quantum_proxy_unproven` refusal now also names the mirror proof: a mirror's copy of the proxy image pinned by a digest whose content is the release's proxy image is accepted, not only a release-stamped digest.
- `egress.tls.post_quantum` is read as `require` only when the stored value is exactly `require`; any other stored value reads as the default (report). No writer stores another value today.
- A git push whose commands spell object ids in upper case is read as git reads it (the same id in lower case), and a command whose ids are not the repository's full hash width is refused.
- A run whose image is not registered as a prewrapped base image, on a control plane that can check one, is now told first how to register it, and an image named by tag is told to register it by digest. A member is told to ask an admin or security admin to register it, and for an image grant on the digest if needed; a workspace is told to select the checked digest as its base image, or run that digest explicitly. The missing image builder is mentioned after, and not at all on the workspace path. On create or preview, the missing-builder, digest-required and prewrapped-not-ready refusals omit a workspace's saved image reference and name it as the workspace's saved base image; the digest-required revive refusal also omits the run's saved reference.
- `wardyn_audit_spool_quarantined_total` is now a gauge, not a counter, and is sent over OTLP metrics as a gauge, not a cumulative sum. The name is unchanged. It is the number of lines in the quarantine file, so it falls when a start re-feeds lines. Alert on a non-zero value; a `rate()` or `increase()` query on it, or a backend that reads it as a monotonic counter, stops working and should read the value instead.

### Fixed

- Resuming or reviving a run, or replacing its proxy through an egress edit, when its runner was removed from the runner pool the run was placed in is now refused `run_runner_left_pool`, naming the pool. The run's lost or live state and its existing proxy policy are left as they were, an in-place egress narrowing still works, an admin bulk restart reports it as that run's `results[].reason`, and a deleted pool answers `runner_pool_not_found`. Add the runner back, then retry. Before, the agent started again on a runner the pool no longer listed.
- The console and the CLI's `run list` and `run get` show a paused run as paused on their next read or refresh after the pause answers, for every pause reason (`manual`, `stopped` and `resuming` too, not only `waiting` and `idle`). A paused run keeps `state: RUNNING`; `paused_at` and `paused_reason` are the signal.
- **`wardyn run --wait` reads a failed run's exit from the run, then from its completion row.** The run's own `exit_code` is the exit when it has one. Otherwise a failed run's `run.complete` audit row is read for up to 30 s (or until `--timeout`), the first read included, so a terminal state announced before the row is written, or a run an older server ended, no longer falls back to `1`. A create or dispatch failure with no exit evidence (an image that cannot be pulled writes no completion row) may wait the whole 30 s before it exits `1`. A row that says the agent never started, or that has no exit of the agent's own (a driver's negative stand-in, a lost kernel policy), ends the wait at once and is not reported as the agent's code; a genuine code is. An exit of `99` read only from the audit row, which the server also uses for a lost kernel policy it could not read, is printed as `exit code 99 (the server did not confirm it as the agent's own)` and still exits `99`. A diagnostic row written without ending the run (a probe failure, a watcher panic) is read past, as is a payload that does not decode. The run is read again while it waits, so a failure reason stamped after the failed state is still printed, and the reason lookup has its own short budget after the 30 s. When no row appears the command exits `1` and says so, and says so differently when the audit trail could not be read. A reason line that only repeated the exit code is no longer printed.
- **`wardyn policy set -f -` reads the command's input**, as every other `-f -` reader does.
- **`wardyn run forward --reconnect` no longer cancels an attempt that had come up** when the process stalled long enough for the settle and give-up timers to both be due.
- **A slow event or output handler no longer cuts a healthy stream** in `pkg/client`: the time a handler spends processing an event no longer counts toward the idle cut.
- **The run header shows the exit code once**, and a kept run's elapsed time stops at the end of its lease.
- **Help and docs wording.** `wardyn apply --timeout` says what ending the wait does and does not do, the scripted-access page words exit `124` as the CI page does, and the workloads exit-code row no longer lists auth under `3` to `5`.
- **A failure notice for a workspace you have left names that workspace.** A delete still running for one workspace no longer takes you off the one you moved to, and an approve that finishes after you move on starts no replay.
- **The Audit page words the four inbound federation actions** (turning inbound federation on or off, and adding, confirming and removing an inbound trust) instead of showing the raw action name.
- **The Walls pool inspector counts only runs that are running as running.** A pending or starting run no longer adds to the "running" figure.
- **The Walls orbit and drag hint shows only in the 3D view.** The list and 2D views show just the keyboard keys.
- **Live approvals: the Azure DevOps, git push and host call cards follow who may decide.** Their buttons go off for a row the list says you may not decide, and after a refusal from the server until a later read says you may; a second click while a decision is out sends nothing more.
- **Live approvals: focus stays in the strip after a decision.** When you decide the row that holds keyboard focus and it leaves the list, focus moves to the next row, else the strip's heading row, else its one line, instead of falling to the page.
- **Live approvals: the Deny confirmation returns focus to where it was opened.** Cancelling or confirming it puts focus back on the caret or Deny button that opened it; if that row left or turned off, on the row, else the strip's heading row, else its one line, instead of the page heading.
- **Files panel: a file that changed after its review offers "Request another review".** When Download approved is refused because the file changed since it was reviewed, the row stops offering the old approval and offers a new review instead. The server still refuses to release the changed file under the old approval.
- **Approve dialog and live approvals: say when only a one-time approval is allowed because the approval rules cannot be read.** A request whose rules cannot be read shows a notice, offers Once as the only choice where one request can be approved, and says so in the choice hints, in place of the usual unit-rule wording. A host request that cannot be approved once shows a line to try again later with nothing to press, and a person who cannot decide it sees the notice only. An older server shows the dialog as before.
- **The run's Policy tab names an agent's rules as the cause of what they changed.** `GET /runs/{id}/policy` gives the change cause `agent_rules`, with `agent` naming the harness, for a host the rules removed or denied, and the console groups those changes under "Your organisation's rules for <agent>" instead of "Set by Wardyn when the run started". Approving a host an agent's rules deny was already refused (`agent_rules_host`, 403) at every scope.
- **An approval row names the scope the server will accept.** Every pending egress row a unit's deciders rule governs now carries `max_scope`: the widest scope the kind takes that the rule's cap allows (a plain egress request takes `once`, `until` or `run`; a host hold takes `once` or `run`, so under an `until` cap it carries `once`), `run` when the rule sets no cap, and `once` while a security caller's rules cannot be read. An exact host hold carries `once`, and a host hold from an older proxy that takes no `once` carries none and reads as not decidable when the cap is below `run`, so a client no longer offers a plain egress or host row a scope the server refuses. Other kinds keep their own scope rules.
- **An approval row says when the rules that govern it could not be read.** A pending approval that a unit's deciders rule could govern now carries `rules_unreadable: true` when the approval rules, the unit tree or the run could not be read for that response. It only marks rows the caller could already see, and it is absent otherwise and from an older server. While the rules cannot be read, a member cannot decide such an approval. A security admin or admin can decide an egress or modern host hold with `once` only, and only with a second person, which the server checks: if the run cannot be read for that check the row is not decidable, except for the admin token's audited break-glass, which skips only the second-person check: its approve still reads the run for the organisation's restrictions and answers 503 if it cannot, while its deny does not. A host hold from an older proxy that takes no `once` cannot be decided. Other kinds keep their own scope rules, and an Azure DevOps request's explicit `run` is refused too while the rules cannot be read.
- **A run held on an approval no one can decide no longer reads "Waiting for an admin".** A host hold from an older proxy takes only `run`; under a deciders rule capped below `run` no one can decide it, so the run's `attention.by` is `none` and the Runs list says "Held, no one can decide it now" instead of naming an admin who cannot clear it.
- **The approvals queue no longer hides a run-store outage.** `GET /approvals?decidable_by=me` answers 503 `run_unreadable` when a run it must check cannot be read, instead of an empty or short list that reads as complete; a run that is gone is still left out, and while a run cannot be read, an approval reached only through a unit's rule is left out without a word, so someone a rule names can get a shorter list than usual until the read recovers (it is not shown to anyone a rule does not name). The list's run filter, its page bound and its scope are now in the database query, an approval whose run has ended or whose wait has passed no longer counts toward the 500-row cap, and `run_id=` set to the all-zero id is refused with 400 `invalid_run_id_param` instead of reading as no filter.
- **A run move refused by the owner's ceiling writes its `run.revive` denied row as the person who asked.** The row said `wardynd` and gave no sign a move was refused; it now names the requester and carries `move_refused`. A move refused because a component was deleted reads the same way as a lost unit membership.
- **A person-filtered audit export that cannot read the person's stored subject answers `503` `audit_export_read_failed`**, as the audit export section promises, instead of `500` `internal_error`.
- **The SCIM Users list answers `400` `tooMany` when a filter selects more than 100 users**, as the Groups list does, instead of reporting the first 100 as the whole set. A filter that selects exactly 100 is unchanged.
- **An MDM device-certificate report from an older runner is refused while no MDM device CA is set**, rather than stored.
- **A boot warning and a `preview_domain` setup row now flag a preview domain that is the console's own host or a subdomain of it**, where a page served from a preview can set cookies the console receives. Nothing else changes: a preview on its own domain gives neither.
- **The Walls views no longer count the push ruleset evidence row (`brokered:git:forge-ruleset`) as an allowed request.** It is classed with the configuration rows, as `docs/AUDIT-ACTIONS.md` describes it.
- **A health probe that carries an assistant token no longer writes an `authz.denied` audit row on every probe.** The same token on any other route outside its allow-list is still refused and recorded.
- **The reusable-image reclaim reads an image's use again at the removal**, which narrows the window in which a launch on another replica that shares the database can lose an image it has just taken. It does not close it: a launch that records its image after that read can still lose it.
- **A confirmation that ends a fetching assistant session now stops a run another confirmation had attached meanwhile**, so no run is left without a session.
- **A decision the proxy queued while the control plane was out of reach keeps its outage marker when it is posted alone.** Every single post of a queued decision (in single mode, after the mode goes single, for a record too large for a batch, and the fallback of a batch) now carries its id and queue time, and `cp_contact` and `contact_age_s` in headers when it was queued in an outage, so the stored row has the marker whichever delivery lands first. The Walls read now shows a row's outage marker and age. A proxy that sends no marker, and a control plane that ignores it, behave as before.
- **The proxy's summary of dropped decisions is no longer counted twice, within the 24-hour storage window.** A summary keeps its id, queue time and count until the control plane acknowledges it, across idle reports, shutdown, the single-post fallback and batch retries, so one the control plane stored but never answered is held, not added again. The hold is the control plane's existing dedupe: it finds the row by run and id among rows stored within 24 hours of the first, so a retry arriving later can still store a second row. Drops after a summary go in the next one.
- **The DNS audit no longer records lookups of the MCP proxy's own name.** An exact, standard-query, Internet-class AAAA lookup for `wardyn-proxy` or `wardyn-mcp-proxy` gets an empty successful answer and no audit row; every other query type and name takes the normal path.
- **The proxy builds its decision-masking set once per change to the registered secrets**, not once per decision.
- **The recovery rehearsal says how to fix a manifest taken without `SELECT` on `drive_object_holds`.** Its detail for such a manifest now says to grant that role the privilege before taking the manifest again, as well as to take it again.
- **A held drive object is attributed to the drive with the longest matching name prefix.** Two drives created before object names carried the drive id, such as `data` and `data-archive`, no longer give `data` a home that does not exist for an object held on `data-archive`, which left the rehearsal `incomplete`.
- **A recovery manifest records how many VM snapshots were `ready`, and the rehearsal ends `incomplete` when there are any, in the manifest or in the restored database.** A snapshot's converted base and layer file stay on the runner that made it and are in no tree of the set, so a restored database can hold a `ready` row whose files are gone. The new `vm_snapshots` check names both counts and does not read the runner; a count it cannot read is `incomplete` too. A manifest taken by an earlier release is `incomplete`: take the manifest again with this release.
- **The recovery rehearsal's version check (T7) compares the target's whole migration set, as wardynd's own startup check does.** It now refuses a target with a migration gap, a lower migration name this release does not know, or a retired migration name without the name that replaced it; before, it compared only the newest name.
- **Image admission reads every page of a referrers listing.** A signature on a later page no longer leaves a signed image refused. Pages are followed only through a same-origin `Link` header, at most 8 pages and 8 MiB in all; a link to another origin is not followed. A listing that could not be read to its end (a later page that is missing or does not parse, a `Link` header that cannot be read, or more referrers than the 64 read) keeps the referrers it did read: if they satisfy the signer the image is admitted, and if not the check is `image_admission_unavailable`, not a missing-signature refusal, and it is not cached. (#4604)
- **A refusal for an image at one registry no longer denies the same image at another.** Image admission keeps a refusal, and shares an in-flight check, per repository the signatures were read from; an admission still holds for the digest wherever it is pulled. (#4605)
- **Cargo's mirror is the sparse-index host's redirect.** With redirects for `crates.io` and `index.crates.io` to different destinations, `.cargo/config.toml` now points the index at the `index.crates.io` destination whatever the order of the rows; a cargo redirect for `crates.io` alone keeps naming the mirror. (#4615)
- **Two feeds on one mirror origin with different tokens are no longer merged into one.** A token is injected per host and port, so a later token-bearing redirect to an origin another redirect already reaches with a different `token_secret_ref` or `token_integration_ref` is refused, with a denied `run.artifact.redirect` audit row (`reason: credential_conflict`). It gets no mirror entry, no tool config and no token of its own, its public registry hosts stay off the run's allowlist, and the earlier redirect keeps working, tool config included. A refused redirect also decides nothing about `go_checksum_db_off`, which is read from the last redirect that is used, and the setup report states that effective state, also when another redirect is unusable. A refused redirect for an ecosystem's index host leaves that ecosystem with no tool mirror: an earlier download-only redirect keeps its network entry and token but is never made the index. Dispatch applies the same verdicts for the run, including a second port of a host on that run: that redirect adds no mirror entry there, and its ecosystem's public hosts are denied on every run, not only under allow-all egress, unless another redirect gives that ecosystem a mirror on the run. Where which redirects a run uses depends on the registries it reaches, setup says the check may be off depending on run egress. Redirects that share the same credential are unchanged. (#4616)
- **A JVM keeps a moved proxy direct.** `-Dhttp.nonProxyHosts` (and the Maven proxy entries) named `wardyn-proxy` even when the run's proxy URL names another host, as `NO_PROXY` already followed the URL. All of them now name the proxy's own host. A test pins the full image's toolchain paths to the ones dispatch sets.
- **A webhook collector's `Retry-After` given as an HTTP date is honoured.** The acknowledged webhook sink read only a number of seconds and backed off on its own schedule for a date; it now reads both forms, as the organisation client already did, from one shared parser. The wait stays capped.
- **The OTLP audit sink no longer retries a collector that refused a batch for good.** It follows the OTLP/HTTP retry rules: a 429, 502, 503 or 504 (or no answer) is retried and waits at least the collector's `Retry-After` (a number of seconds or an HTTP date, at most 30 seconds); any other status, a 400, 401, 403, 404, 413 or 500 for example, drops the batch at once and counts it in `wardyn_audit_sink_drops_total{sink="otlp"}` instead of sending it two more times. A reply that accepts a batch but rejects some records is counted as before.
- **The trace relay refuses look-alikes of the sink's reserved service name.** An app export whose `service.name` equalled the OTLP sink's `service_name` was refused only on an exact case-insensitive match. The name is now compared after dropping surrounding white space and invisible characters, turning any dash into `-` and applying Unicode NFKC, and a `service.name` that is not a string (an array or key-value list) is refused. Attribution was never at risk: the relay stamps the run and the evidence source on every relayed resource.
- **A failed Key Vault token refresh now counts toward the once-every-30-seconds limit.** Only a successful token fetch was timed, so repeated `401` answers from the vault during an identity-provider outage each started another exchange. The attempt is timed whether or not it succeeds, and a `401` that cannot be renewed answers with the token failure (transient, with the endpoint's error code and no credential data) instead of the vault's bare `401`.
- A run refused for `kernel.enforce: on` now names the Kubernetes substrate, not an executor, in its failure sentence.
- The sandbox placement (`WARDYN_K8S_SANDBOX_PLACEMENT`) refuses a `podLabels` entry `wardyn.kernel-enforce`, which only a pod built under `kernel.enforce` may carry.
- A user namespace probe that times out while the node's runtime cannot start the pod now reports the kubelet's `FailedCreatePodSandBox` message as its reason, not only that it gave no verdict.
- With `kernel.enforce` and user namespaces both on, the user namespace probe runs on the architecture `kernel.enforce` pins the pod to, so it no longer qualifies a node the pod cannot be placed on.
- `wardyn-tetragon-ingest`, gVisor monitoring: a `live`, `partial` or `lost` coverage row the sink's full buffer refused stays owed and is written again (at bind, at the startup sweep, at close and at shutdown) instead of being marked written, a point it refused counts toward the run's `unattributed_total`, a `lost` row carries that total, a `live` row is retried while the stream is busy and always precedes its `partial`, a restarted stream carries the old one's totals on, an unlisted container still gets the startup sweep's `lost` row, and a stream that restarts while the old one's Docker check is outstanding is no longer followed by the old stream's `lost` row. A canceled Docker check leaves the container to the shutdown's `lost` row.
- The Compose `wardyn-tetragon-ingest` service passes `WARDYN_GVISOR_MONITOR_SOCKET` and `WARDYN_GVISOR_RUNSC_ROOT` through, and carries a commented mount for the socket directory.
- **Kubernetes keep and revive:** reviving a kept run now waits for every container of its pod, the agent first and then each extra container, and names the one that does not start.
- **Kubernetes teardown** no longer reads a run Service it is not allowed to read as already gone. If the Role refuses both the delete and the read of the run's Service, teardown reports the refusal and leaves the NetworkPolicies for the orphan sweep, instead of reporting success with the Service still there. On a server-mode install with `k8s.rbac.create=false` and keep off, if Kubernetes refuses the deletion, teardown continues only when a follow-up `get` confirms the Service is absent. Otherwise it reports the refusal and retains the NetworkPolicies. Grant `delete` and `get` on `services`, as the chart's own Role already does; runnerd is unaffected. An MCP server's Service is handled the same way.
- **Kubernetes quota fit:** the estimate now counts the run's own Service against `services` and `count/services` quotas, only where the run makes one (server mode with `k8s.runService.enabled` on).
- **Helm chart:** `k8s.agentSandbox.keep.enabled=true` with `k8s.runService.enabled=false` (or `WARDYN_K8S_AGENT_SANDBOX_KEEP` in `env` or `extraEnv`) now stops the render with a message naming both keys, instead of installing a server that refuses to start.
- **Kubernetes pod watch:** when the API server ends the shared pod watch on its timeout, the watch resumes from its last position without waking every waiting run. Waiting runs are woken only when the resume fails or a change for their pod arrives.
- **Kubernetes run output:** a re-read of an exited container's log that is cut during the skip is read once more before the log is called rotated, so output is no longer declared final early.
- **Kubernetes run output:** a burst of pod changes while log reads are failing no longer ends the output tail after 30 s instead of 60.
- **A push approved after its bytes were given back is audited as `brokered:git:push-held-resend`.** It shared `brokered:git:push-held` with an admin's deny, so the audit row could not tell a person's no from a push that only needs sending again. The threat model now says "scan budget", not "slot", for the weighted inspection budget.
- **The egress proxy tries every address a host resolves to, on ordinary direct egress.** It dialed only the first, so a host whose first address was unreachable failed even when another answered. All the addresses are vetted as before and are dialed in order, each attempt given the time left in the dial's overall budget divided by the addresses still to try (so a fast refusal leaves its unused time to the later addresses), and an address that never answers cannot use it all. A dial that failed on every address, refused or timed out at the proxy's own limit, drops the cached DNS answer; a cancel or the caller's own deadline running out never does. Hosts on a corporate upstream's bypass list take this direct path too, and hosts routed through the upstream are resolved by it. The LLM gateway route and the control-plane and trusted-host forwards still use one address.
- A Windows VM run whose recording floor rose after create is refused at dispatch with `windows_vm_feature_refused` and the recording sentence, before its sandbox is asked for, not later with a generic `sandbox_create` error.
- A preview URL on a Windows VM run is refused with `409 windows_vm_feature_refused` at create, at its ticket and when a stored one is opened, as every other door of a desktop-only run is.
- A queued run's quota check refuses a need above a hard limit of zero that a quota sets, as it does one above a hard limit above zero, instead of leaving the run to wait for ever; a quota that does not name the resource leaves the run admitted.
- A run that ends with exit code 99 while its policy record cannot be read shows the same failure reason after a reconcile as after a normal end: the generic "exit code 99" line is shown by neither.
- A failed or timed-out probe of the agent after it exits is tried once more, so the run keeps the driver's reason for the exit.
- A failed recording start no longer leaves the workspace busy: a start whose claim of the workspace's import slot answered an error after storing it now clears the slot, so the next start is not refused as already running.
- When a recording launch fails after its run may have been stored, Wardyn saves the launch failure on the recording before it ends the run, so a concurrent workspace read keeps that failure on the recording instead of replacing it with the generic one.
- A model-limited run keeps its gateway's interception entry when the gateway's grant is withheld, at dispatch and again at revive, so a direct call to the gateway is checked against the model list instead of refused as an opaque tunnel.
- A Linux VM run's guest sensor is decided from the dispatch's one retried site configuration read, so a transient read failure no longer leaves it off.
- A revived task run that gains review paths from a restriction is marked unattended, so by default the proxy refuses a push that would need review rather than holding it for an approval nobody is there to give; an organisation that sets `hold_unattended` to `hold` keeps the hold, waiting for an approver.
- **A recording that cannot fill a run's incomplete output is no longer read again and again.** An incomplete stdout row whose recording held other bytes or fewer, or was not a cast at all (the plain log a recorder without asciinema uploads), could never be filled, yet each authorised read of it cost a recording read every 5 minutes for as long as it went on, and the run's teardown waited for the first read in full. Each server now remembers, per row and recording revision (for the Postgres store, a digest of the transaction ids that wrote each part, so a recording written again with the same length is read again), that the recording was judged unable to fill it, and reads it again only when the revision changes or 10 minutes pass (a transaction id can recur after a wraparound); the file store and any store that reports no revisions are always read. A read that fails partway through an event is retried, never judged. The read that follows a run's end waits at most 3 seconds for the recording's revision, its content and the masking checks on it together, after the retry is queued on the run's own budget; one that does not finish stays pending, and the sweep reads it with the full budget once its 5-minute claim goes stale.
- **A recording part committed after a fill is read into the run's output.** When a recorded run's captured stdout came out incomplete, its recording filled the output row, but the recorder uploads before it exits, so a part committed after the fill was never merged and the row stayed shorter than the recording. An upload now reads the recording into a row it already filled, as it does for incomplete stdout.
- **A recording store that cannot erase a run is refused when it is selected.** A person's erasure drops the output derived from recordings before it asks the recording store to delete them, so a store without `recording.RunDeleter` left recordings behind after the output was gone. `recording.New` now refuses such a store with `recording_store_cannot_erase` and a sentence, so the daemon does not start with it, and the store conformance suite requires erasure, including repeating it after an attempt whose context was cancelled. Both built-in stores (`pg`, `fs`) erase; only a third-party store is affected.
- **A left-running process no longer holds `wardyn-rec` open on the plain-log path.** A background process that never exits and never closes its inherited stdout or stderr (`server &` with no redirection) kept the recorder's pipe open, so the recorder never delivered, wrote its closing line or exited. It now waits 10 seconds after the agent exits, then lets the pipe go: the recording is delivered with what the log held, a best-effort line on stderr says so (a stderr nobody reads cannot hold the recorder), and the stdout copy ends without its closing line, so the run's output reads as incomplete. A log that cannot be written (a full disk) is reported the same way and no longer ends in a clean closing line: the recorder exits 1, or with the agent's own status when the agent failed. A terminal that is slow, stalls or goes away no longer holds the recording back: each chunk goes to the log first. While the agent runs, a terminal with 16 chunks waiting holds the agent's output for up to 5 seconds per chunk, and one that completes no write in that time is given up until it completes one again: what it cannot take is dropped, a best-effort line on stderr says so, and the recording holds all of it. Once the agent exits, the log takes the rest of its output at once, and the terminal is given the rest for as long as it completes a write every 5 seconds, for at most 1 minute after the exit. On Docker, where that terminal is the run's stored output, the runner asks the recorder to frame it (`WARDYN_REC_FRAME`): a first line before the agent starts, and a last line only when the terminal copy holds all of the agent's output; the runner drops both. Output that opened with the first line and lacks the last (a copy that dropped output, a recorder that stopped, a container that went away) is now stored as incomplete instead of as complete, ending with a line that points to the run's separate recording; the recording does not fill it, and the separate recording may be unavailable if delivery failed. Incomplete is not proof that output was lost: a best-effort diagnostic that reaches the terminal after the last line leaves it out too. The task writes to the same terminal, so the lines say what the recorder saw, not what the task did, and a task can forge or bury the last line. Output is stored as before, complete even when the copy dropped output, when no first line arrives whole: from an image whose `wardyn-rec` predates this, from an agent run as the container's main process (krun), from a recorder whose first line was not written in full within 2 seconds, and from a recorder using asciinema, which keeps no copy of its own. A first line the terminal takes only after those 2 seconds can still land, and the whole output is then stored as incomplete. A failed delivery, an error that ends the recorder (a rejected argument and its usage text included), and a stdout copy (`WARDYN_REC_STDOUT`) whose first line or rest the stdout did not take in time are reported on stderr best effort too, so a stderr nobody reads cannot keep the recorder from starting the agent or from exiting with the agent's status, or 1 after an error. That bound covers the recorder's own diagnostics only: with asciinema, asciinema writes its diagnostics to the same stderr itself, unbounded, so a stderr nobody reads can still hold asciinema, and the recorder waits for it. The recorder survives a closed stdout or stderr in every mode.
- **A weekly schedule is made on the weekday you confirmed.** The New Run dialog now sends the weekday its "Repeats every week on ..." line names, and `POST /run-schedules` takes it as `weekday` (0 is Sunday). If the first start has since fallen on another weekday, because the dialog sat open across the chosen minute, the server answers `409` `run_schedule_weekday_moved` (the first start by the server's clock, as an RFC 3339 time, in `detail`) and creates nothing; the dialog shows that start's weekday, without a first date when its own clock finds a different first start, and asks you to create again. A client that sends no `weekday` is unaffected.
- **Schedule health no longer reports success while bookings cannot advance.** The repeating-schedule sweep used to answer success once its first read of the due list worked, even when every later read or write failed. A failure on one schedule's turn (a store read or write, a pause, or a booking the server answered 5xx), a failed erasure or cancel of a booked run, or a failed read of the runs that owe one now lets every other due schedule run, then fails the tick with how many schedules and runs were hit and how many schedules are already past their time, so the sweep health row and the log show it. A failed read of the owner's standing after a booking no longer cancels that booking and pauses the schedule: the booking is recorded on the schedule, and a later tick settles it without booking again, cancelling it and pausing the schedule if the owner can no longer act. That cancel is recorded in the same write as the pause, so a cancel that fails, or a restart, is retried on the paused schedule. A booking is now stored only while its schedule is still active at that start under the authority the sweep read, and is recorded on the schedule in the same transaction as its run: one its owner paused and resumed in between stores no run and no key, and the next tick books the start under the new authority. A booking whose owner is still live but idle or has gained a group is kept, and the schedule still pauses. A pause or a record the sweep decided is written only if the schedule still holds that authority, which every resume replaces, even two at the same instant, so one its owner paused and resumed meanwhile is decided again under the new authority; a cancel the sweep owes, or a booking it holds for a later tick, is still recorded. A resume keeps a start whose booking is not yet settled, even one already passed, and never goes back to a start already booked, so that booking is settled once and a cancel it owes is not lost; the schedule then moves to the first start after the resume, never to one that fell while it was paused. A booking stored before the upgrade and known only by its key can still be skipped once by a resume after its start: its run is not recorded on the schedule. The schedule shows a booking as soon as its run is stored, so a pause, a Delete or a failed re-read of the schedule after that no longer cancels it: a pause or a Delete keeps it as it keeps any booked start, and while scheduled runs are on, a booking held on a paused schedule is now recorded too, unless its stored rule or authority cannot be read, which is logged each tick. Deleting a schedule whose booked run's cancel is still owed finishes that cancel first; while the cancel is still owed, the delete is refused with `409 run_schedule_cancel_pending` and the schedule stays. A failed read leaves the booking for a later tick to record, and now also fails the tick. A schedule deleted before its booking is recorded keeps the run, with no `run.schedule.fire` row for it. Only an erasure of the owner's run tasks, or a schedule already deleted when the run was stored, still blanks and cancels a booking.
- **Many more schedules sharing a start time are booked before it.** The repeating-schedule sweep used to take one page of 50 due schedules per 30-second tick, so a few hundred schedules sharing a start time could not all be booked in the two minutes before it, and a page of schedules that kept failing could hide the ones behind it. A tick now reads the due list by keyset in up to ten pages of 50, in two lanes: at most 500 schedules a tick, so at most 2,000 sharing a start time over the four ticks before it, a ceiling reached only when every booking goes through in time. One lane reads on from where the last tick stopped and never goes back, so a due schedule is reached as soon as the ones ahead of it are read, at least 350 a tick however many keep failing behind it. The other reads again, from the front, the schedules already passed that are still due, at least two pages a tick while there are any, so each is retried within two such rounds of 100 a tick; pages it does not need go to the first. A schedule made or resumed within two minutes of its first start, which can sort behind where the first lane has reached, is read on every tick until that start, ahead of the retries, while fewer than 50 such schedules sort before it. The runs that still owe an erasure and the bookings whose cancel is pending are read the same way, two pages of 50 a tick, so a few that keep failing no longer hide the rest. The positions are kept in memory, so a restart reads from the front. A schedule's booking is still keyed to its slot, so a repeated read books nothing twice.
- **Replacing the MDM device CA reconnects each connected Mac runner.** Setting or clearing the CA already did; replacing one CA with another left a Mac that held only the old CA's certificate refused for up to 6 hours. The check now compares a hash of the stored CA.
- **A runner's output that ends cleanly finishes its sink at once.** The last bytes were recorded on a context the closing link could cancel, which left the output to the 30 s stall recovery.
- **A stalled output write no longer holds up the run's create reply or the output sink check.**
- **A runner whose output attaches after the sink moved to another process hears a refusal**, not a cancel, so it keeps its buffer unacknowledged.
- **Recovering a run's output while the agent keeps writing no longer fails part way.** A full runner buffer could drop bytes the recovery had not read yet, which ended it as unrecoverable. The runner now keeps them while the recovery reads, for up to 3 minutes after it stops, and gives up a recovery whose stream is not open within 30 s.
- **A run stopped while its proxy reconnects to `wardyn-runnerd` still has its decisions drained.** When runnerd ended a proxy's decision-sink session, as it does after a restart or when the organisation's record version changes, a run stopped before the proxy reconnected was stopped undrained, and the records the proxy still held were written off as an `upper_bound` loss. The stop now waits for the reconnect inside the same 5-second bound, asks the new session again if the first one ends before it answers, and, on Docker runners, logs a drain that still fails, with the run. A late reply from a session the proxy had already replaced no longer turns an `exact` loss into an estimate. A loss is now recorded as `exact` only when runnerd read the stopped proxy's connection to its normal end, between two messages, after the drained reply. Any other settlement records an `estimate`, the basis `builtin:spool-lost` rows called `upper_bound` before: the larger of the loss the proxy last reported and the credit it still held. It is no bound either way, since unused credit counts and a decision the proxy dropped after its last report does not. While runnerd keeps running, it is never less than a loss the proxy reported, which it could be when the proxy had used all its credit; a runnerd restart before the proxy reports again can record a lower estimate. Rows written before keep `upper_bound`, so a rule that matches the cause's `(upper_bound)` ending should also match `(estimate)`. On Docker runners, a stop for a policy generation that found a proxy started by this release, and completes after a revive replaced that proxy, no longer drains or settles the replacement: the drain stopped the replacement admitting decisions, and the settlement cut it off from runnerd.
- **`wardyn-runnerd` logs a proxy its decision sink refuses for a classical key exchange.** A proxy that offered no hybrid post-quantum group (a non-release build, or `GODEBUG=tlsmlkem=0`) was dropped with no runnerd log line, and the proxy saw only a `bad certificate` alert. runnerd now logs `decision sink refused a peer` with the proxy's address and the hybrid requirement, as the other Wardyn-to-Wardyn listeners do.
- **A computer folder refused on a Kubernetes runner says why.** When the agent's container had ended and the folder was on no volume the sandbox's main container shares with it, the server showed the generic `sftp server missing` sentence, with the cause only in parentheses. With the server and the runner both on this release, it now shows its own reason: the agent's container has ended, and the folder is on no volume the sandbox's main container shares with it.
- On a macOS VM run, refusals of more of Apple's background service hosts (software and push service set-up, location, news, weather and stocks, among others) carry `dest_category: apple_system_service`, so `?exclude_dest_category=apple_system_service` leaves them out. Only the tag changes: these hosts are not denied or allowed differently. Rows stored before the upgrade keep their original data.
- A macOS VM run refused because the default size is under the VM's minimum now names the field to set on the run request and its least value in that field's units (`resources.cpu_millis` in milli-CPU, for example 4000 for 4 CPU; `resources.memory_mib` in MiB).
- The upgrade notice on `/setup/status` for the recorded-output change of 0.11.0-rc.12 no longer says no setting restores the old source: it names `recording_output: recording-only` (added in 0.11.0-rc.13). It says to point older `WARDYN_AGENT_IMAGES` refs at current images and rebuild pre-wrapped images on the current agent-base before requiring it, because a `wardyn-rec` older than 0.11.0-rc.13 rejects the `-recording-only` flag and the task does not start. In the default stream mode, an older recorder gives no live output, and the recording can still fill it after the run exits.
- An Azure DevOps run whose policy allows all egress, or allows the Microsoft sign-in host (with no port, or port 443), now records why it has no Azure CLI sign-in (`run.ado_cli.skip`, reason `policy_reaches_entra`).
- An audit event the spool set aside after the database refused it is tried again each time wardynd starts, so an event refused by an older release for a cause since fixed (for example a NUL in a refused request's path) reaches the audit log. Events still refused stay set aside. A timeout, a deferred seal or a lock wait stops the pass until the next start.
- When a run's `correlation_id` is a W3C `traceparent`, the rows written before the run's masking is complete (`run.create`, `run.ceiling.reassert`, `run.upstream_proxy.resolve`) now carry it too, so their spans carry `wardyn.correlation_id`; on a run without run tracing, these three rows' spans join the caller's trace, with the caller's span as parent. It is caller-supplied and is copied unmasked to every configured audit sink, with run tracing on or off, while the replica exporting the row lacks the run's complete masking, so put only trace context in a traceparent, never a secret. The choice is made when the row is exported, from the run's masking then, not from the stored `mask_scope` label: a row held for re-sealing can be exported after the run is covered and then carries an ordinary masked id. `run.create` is also written for some failures after the sandbox was created. Any other correlation id is still left off those rows while the exporting replica lacks the run's complete masking, and goes out masked as before once it holds it. The stored audit trail and the acknowledged-delivery webhook are unchanged.
- **Teams approval cards now follow Microsoft's documented webhook trigger schema:** every attachment carries `contentUrl`, explicitly `null`, beside its `contentType`.

### Known issues

- On Docker runners, a stop or cleanup that does not read the proxy's key still settles the run's current proxy, whichever it is: a stop for no policy generation, which also drains it, a removal by name, and a stop that finds no proxy while a revive is starting the next, or a proxy started by an earlier release. If a revive's replacement is already serving by then, it is cut off from `wardyn-runnerd`, and the credit it holds is counted in a `builtin:spool-lost` row (#4656).

## [0.11.0] — 2026-12-06

More kinds of run and more control over where they run. On Kubernetes a run can carry up to four extra containers
beside its agent; a run can be paused, though some runs cannot, a container run can ask for a GPU, and repeating
runs can be scheduled.
Windows VM sandboxes start from an image your organisation registers, and have not yet been tried with a real Windows
image on a real host. MCP servers that start from a command can run in a sandbox of their own. Organisations get sites,
team drives, drives kept on their own Kubernetes runners, runner labels, drains and walls, agent rules per harness,
governance changes that can need more than one approver, candidate allowlists, and allow and deny lists kept from a
file. An AI assistant drafts runs, unit changes and templates with each person's own model credential when the
provider takes one. Model
providers can list the models they serve and map a gateway's deployments, runs record their usage and can be traced,
and each audit sink can redact what it exports. The Kubernetes agent-sandbox backend is no longer experimental, and is
supported with agent-sandbox `v1.0.9` only. Links between Wardyn's own components require a hybrid post-quantum key
exchange, audit checkpoints can be signed with Ed25519 and ML-DSA-87 together, and secret scanning adds the gitleaks v8
rules. Kernel enforcement on Kubernetes, gVisor runtime monitoring, pod hardening and an embedded OPA egress engine are
opt-in.

This is the first final release of the 0.11 line, after 14 release candidates. Upgrading from 0.10.x, read the
0.11.0-rc.1 to 0.11.0-rc.14 sections of the [v0.11.0 changelog](https://github.com/cjohnstoniv/wardyn/blob/v0.11.0/CHANGELOG.md), newest first: they list every
change in detail. Apply the "Before you upgrade" steps for the features you use, and where a later candidate corrects
an earlier one, follow the latest: for example, 0.11.0-rc.11 says to upgrade older runners, or change a mirrored or
digest-pinned proxy image, before turning on run tracing, 0.11.0-rc.12 lets a run on such a runner start untraced, and 0.11.0-rc.13 accepts a proven digest
mirror of the proxy image. Many features new in 0.11 stay off until an admin
turns them on, with a `features` key in site config (0.11.0-rc.1) or a `WARDYN_*` setting that the candidate's section
names; some, such as pause (0.11.0-rc.6) and extra containers (0.11.0-rc.4), have no switch, and the defaults that
changed are listed below. Take a database backup first: going back to a release without list
sources means restoring the pre-upgrade dump, as for any forward-only migration (0.11.0-rc.8). A restored dump does
not revoke an Azure DevOps list token already issued: before restoring, revoke each one in Azure DevOps, or retire each
version in Wardyn and keep a release that serves list sources running until the retired copies have been removed after
their grace period. If you unbind by updating an Azure DevOps source, do so before retiring its token (0.11.0-rc.9;
see [Rolling back](https://github.com/cjohnstoniv/wardyn/blob/v0.11.0/docs/operations/egress-list-sources.md#rolling-back)). There is no rolling
upgrade across 0.11.0-rc.4, so stop every older replica before the first new one starts (0.11.0-rc.4). Upgrade the
organisation before its devices (0.11.0-rc.4). Upgrade in stages: if a run uses review paths, first bring every runner
older than 0.10.4 to 0.10.4 or later (or set `WARDYN_PUSH_HOLD_REMOVALS=false` for now, 0.11.0-rc.7), then upgrade
wardynd to 0.11.0, then its runners (0.11.0-rc.11, 0.11.0-rc.13). Before rolling wardynd back below 0.11.0-rc.13, end every
runner-hosted run, untraced ones included, and keep its runner connected until the run's exit has reached the
organisation. Confirm the drain run by run: let each run end on its own and look for its `run.complete` row; for a run
an operator already stopped there is no such row, so look for its `runner_execution_exits` row by `run_id` and
`generation`. A quiet runner log confirms nothing, and a drain you cannot confirm either way means putting off the
downgrade (0.11.0-rc.13). Update
`wardyn` before you verify a hybrid audit checkpoint or use a keys file refreshed after the upgrade (0.11.0-rc.13).
Register `runsc-trace` on each Docker host before you turn on `features.gvisor_monitor.enabled`, as
[gVisor runtime monitoring](https://github.com/cjohnstoniv/wardyn/blob/v0.11.0/docs/operations/gvisor-runtime-monitoring.md#turn-it-on-docker) describes
(0.11.0-rc.13). On a split-role install, the "Split-role installs" bullets of the
0.11.0-rc.9, 0.11.0-rc.11, 0.11.0-rc.12 and 0.11.0-rc.13 sections of that changelog name the grant for every table the
0.11 migrations add.

### Defaults changed by this upgrade

Each entry names the candidate that first shipped it; its section of the
[v0.11.0 changelog](https://github.com/cjohnstoniv/wardyn/blob/v0.11.0/CHANGELOG.md) has the detail.

- **Each run on the server's Kubernetes cluster reaches its proxy through its own ClusterIP Service** (rc.4), and its
  agent pod is created together with its proxy pod; from rc.9, a run with extra containers creates its agent pod only
  once its proxy is ready. With `k8s.rbac.create=false`, the runs Role needs `create`, `get`,
  `delete` on `services` and `create`, `get`, `update`, `deletecollection` on `endpointslices.discovery.k8s.io`, and
  each run counts against a `services` or `count/services` quota in the runs namespace. For the 0.11.0-rc.3 path, set
  `k8s.runService.enabled=false` (`WARDYN_K8S_RUN_SERVICE=off`), which came in rc.5.
- **The chart renders two run Service admission policies and their bindings** (rc.4). They need Kubernetes 1.30 or
  later serving `admissionregistration.k8s.io/v1`, and the chart refuses to render otherwise. From rc.5,
  `k8s.admissionPolicies.create` decides it and, unset, follows `k8s.rbac.create`. An install with
  `k8s.rbac.create=false` that keeps them sets `k8s.admissionPolicies.create=true`. A platform team that takes the
  policies over first applies two ValidatingAdmissionPolicies and two bindings named unlike the chart's, confirms both
  bindings enforce `Deny`, and only then upgrades with `k8s.admissionPolicies.create=false`: that upgrade makes Helm
  delete the chart's two policies and two bindings, and an object applied under the same name is deleted with them.
- **Wardyn refuses to boot when a pinned CC2 or CC3 RuntimeClass tolerates a taint but has no
  `scheduling.nodeSelector`**, or cannot be read, or when `k8s.sandbox.tolerations` tolerates a taint the class
  tolerates, or a selector key disagrees (rc.4). Before upgrading, add the selector and remove from
  `k8s.sandbox.tolerations` any toleration the RuntimeClass already carries.
- **Runs on the server's Kubernetes cluster need the cluster to keep pod source addresses** on pod-to-ClusterIP
  traffic (no kube-proxy `masqueradeAll`), and its CNI must apply NetworkPolicy after Service translation (rc.4).
  Interactive runs there rely on the agent image's own wait for its proxy, which Wardyn's images have had since 0.10.0.
  An image built before that, or a custom one without that wait in `agent-run`, may find its first requests refused;
  nothing leaves the sandbox.
- **Audit rows are hashed with a per-row salt (hash format 2)** (rc.4). An older `wardyn audit verify` cannot check a
  new row (it exits 1, 3 or 0 depending on the export, 0.11.0-rc.6): verify a new export with the 0.11.0-rc.4 CLI or later. An older replica that keeps running
  reports a chain break at the first format 2 row, so stop every older replica before the first new one starts. That
  floor is for salted rows: once a hybrid key exists, `wardyn audit keys` serves a `wardyn-audit-keys/2` file, which a
  CLI older than 0.11.0-rc.13 refuses, as it fails every `wardyn-audit-checkpoint/3` (rc.13). Update `wardyn` before
  you use a refreshed keys file or verify a `/3` checkpoint.
- **With the image builder on, reusable custom-image wraps are removed** (rc.4): a `wardyn-byoi/reuse:<key>` wrap more
  than a week old that no run has been started on for a week. Each pass that removes one writes an
  `image.reuse.reclaim` audit row.
- **`WARDYN_MCP_LOCAL_SERVERS` is removed** (rc.5, as the 0.11.0-rc.7 notes correct; the 0.11.0-rc.6 notes have the
  detail). An MCP server that starts from a command runs only in a sandbox of its own, with `WARDYN_MCP_OWN_SANDBOX` on
  and your organisation's Local MCP servers setting On. Its sandbox gets none of the run's files. End any run that uses
  one before you upgrade: a revive afterwards does not restart it.
- **A push that removes a file matching `require_review_paths` is held** (rc.7), like one that changes it
  (`WARDYN_PUSH_HOLD_REMOVALS`), and refused on an unattended run unless its policy sets `push_rules.hold_unattended`
  to `hold`. On a `git_pat` remote the broker cannot read, every push that moves an existing branch is held. Any run
  with review paths, in its policy or a push rule set, is refused on a runner older than 0.10.4
  (`runner_proxy_setting_unsupported`), so upgrade every runner to 0.10.4 or later before the server, or set
  `WARDYN_PUSH_HOLD_REMOVALS=false` until you have. That setting also keeps the 0.10.x behaviour.
- **A held unit or boundary change that was waiting at upgrade and adds a wildcard or shared-host entry is refused
  when approved** (rc.7, `domain_reason_required`). Propose it again with a reason.
- **A live run whose recorded workspace or organisation component has been deleted can no longer be extended,
  resumed, revived, restarted or moved** (rc.7): `409` `unit_membership_gone` (`component_gone` for a component), and
  `403` `move_destination_refused` for a move. Its service lease is not renewed either: a denied `run.end.set` row, and
  the run ends at its lease. For a deleted workspace, start a new run without that workspace.
- **Runs that use a strict workspace or an organisation component pinned to a unit are held to a membership in that
  resource's unit or one under it** (rc.7), whatever unit the run is in, at extension, lease renewal, resume, revive,
  admin restart and a move to another runner. A run launched outside governance is exempt. Before upgrading, find the
  live runs whose owner holds no such membership: they will need a new run.
- **`WARDYN_IDENTITY_NARROWING` defaults to `enforce`** (rc.8). A unit or group decider without the host's
  `egress_host` grant cannot approve an egress host request, a restriction on another user type a person's sign-in
  matches narrows them, and a person with a stale or truncated group snapshot can be refused with `403`
  `groups_snapshot_stale`. Coming from 0.10.x, start with `WARDYN_IDENTITY_NARROWING=audit`, read the
  `approval.authority.alert` and `governance.restriction.alert` rows, then unset it. To keep the audit-only behaviour,
  set `WARDYN_IDENTITY_NARROWING=audit`.
- **`WARDYN_SPIRE_SELECTORS` takes only the four run-entry selectors** (rc.8). A hand-set value with any other k8s
  selector refuses boot; remove the extra selectors before you upgrade.
- **Approvals still pending when you upgrade can no longer be approved or denied** (rc.9), a `credential_reauth`,
  `human_takeover` or `file_download` request apart, because they carry no policy stamp. Decide them first.
- **A request that waited for a person is judged against the run's denies again** (rc.9), so a live egress edit that
  denies its host stops it. This covers host rule holds, `approve_each` holds and a domain's first-use approval, not
  the kubectl write, MCP `approve_each`, push, Azure DevOps and credential holds. On a run started before the upgrade,
  a request already waiting can still be sent once approved: revive or restart older runs if you need that at once.
- **Approving a CLI sign-in needs the code `wardyn login` prints** (rc.10), typed on the approve page, which no longer
  shows it (`WARDYN_CLI_SIGN_IN_REQUIRE_CODE`). For the old behaviour, set `WARDYN_CLI_SIGN_IN_REQUIRE_CODE=false`.
- **A host-scoped `env_secret` or `file_secret` grant puts a placeholder in the sandbox** (rc.10), not the value,
  unless it misses a limit, and the run's proxy fills it only in the `Authorization` header of a request to that host
  (`WARDYN_ENV_SECRET_PLACEHOLDERS`, `WARDYN_FILE_SECRET_PLACEHOLDERS`). A program that uses the value any other way
  now fails. Each switch covers its own grant kind: for the old behaviour, set `WARDYN_ENV_SECRET_PLACEHOLDERS=false`
  for `env_secret` grants and `WARDYN_FILE_SECRET_PLACEHOLDERS=false` for `file_secret` grants, and both to restore
  both.
- **On a person's own runner, a host-scoped `runner_resident` grant gives the runner a placeholder** (rc.10), and
  requests to that host leave from the organisation's network (`WARDYN_RUNNER_SECRET_PLACEHOLDERS`, separate from the
  two above). For the old behaviour, set `WARDYN_RUNNER_SECRET_PLACEHOLDERS=false`.
- **A run's proxy replaces a credential it holds with `<secret-hidden>` when a response echoes it** (rc.10)
  (`WARDYN_PROXY_RESPONSE_SCRUB`). A runner older than 0.10 cannot scrub, so most new dispatches there are refused
  until it is upgraded. Set `WARDYN_PROXY_RESPONSE_SCRUB=false` to turn the scrub off for new dispatches; a run already
  stored with the scrub keeps it on revive.
- **With `WARDYN_GIT_PAT_BROKER` `off`, an operator's run that would put its `git_pat` in the sandbox is refused**
  (rc.10) with `git_pat_broker_off_resident`, as a member's run already was (`WARDYN_GIT_PAT_BROKER_OFF_REFUSED`). Set
  `WARDYN_GIT_PAT_BROKER_OFF_REFUSED=false` to let operators' runs hold the PAT again.
- **AWS requests are signed again at the proxy** (rc.10) for a `bedrock_sso` provider's lane or an AWS CLI component's
  when the proxy can sign for every one of its AWS hosts (`WARDYN_AWS_SIGV4_AT_PROXY`), and the proxy refuses some
  requests the sandbox could send before. A runner older than 0.10 is refused such runs. Set
  `WARDYN_AWS_SIGV4_AT_PROXY=off` to keep the role credentials in the sandbox; unset now reads as on.
- **A refusal on a configured model gateway reads `the configured model gateway`** (rc.11), or `model provider
  "<name>"` in a run whose providers map deployments, where it named the vendor the gateway fronts. Update any script
  that matches the old text.
- **Relayed UI requests carry `X-Forwarded-Prefix`** (rc.11). An app that trusts its proxy's prefix header and was also
  started with that path as its base path now gets the prefix twice. No setting removes the header; such an app should
  keep one source of its base path.
- **Model calls Wardyn cannot parse are recorded as not counted (`unknown_shape`)** (rc.11), so `uncounted_calls` can
  rise where it read 0, and on a runner whose audit spool is full such a call can be refused. No setting restores only
  the old coverage; `WARDYN_MODEL_USAGE=off` stops these rows and every
  token count.
- **Runs record their CPU time and peak memory** (rc.11). For no readings, set `WARDYN_RUN_USAGE=off`; the label on the
  start histogram stays.
- **`wardyn_run_start_phase_seconds` gains a `confinement_class` label** (rc.11), so un-aggregated queries return one
  series per class.
- **Every Linux, macOS and Windows VM run records one `kernel.sensor.bypass` row at dispatch** (rc.11), with reason
  `linux-vm-host-ebpf-blind`, `macos-vm-host-ebpf-blind` or `windows-vm-host-ebpf-blind`, so a rule keyed on its
  reasons sees three new values, on VM runs that had no row before.
- **A model provider's `extra_headers` go only to its gateway's own host, port and scheme** (rc.11), or an alias host
  of it. For the old behaviour, call the gateway on its configured `base_url` port and scheme.
- **Java sandboxes trust the run's CA** (rc.11). Where an image has a `keytool`, `JAVA_TOOL_OPTIONS` gains a trust
  store with the JDK's default trust and the run's CAs, and a JVM prints `Picked up JAVA_TOOL_OPTIONS` on stderr. For
  none of it, set `WARDYN_SANDBOX_JAVA_TRUST=false`; for one image or command, name your own trust store.
- **The `otlp` sink marks its spans as sampled** (rc.11) with `"traces": true`, so a Collector's unconditional
  `trace_flags` policy keeps every trace containing a Wardyn span. For the old result, replace or scope that policy,
  and sample Wardyn's traces with a `string_attribute` policy on the sink's `service_name` inside an `and` policy with
  a `probabilistic` one.
- **`wardyn run forward` reconnects when its connection drops** (rc.11), on the gateway path except on Windows, so a
  script that waits for it to exit waits through reconnects. Pass `--reconnect=false` for the old behaviour.
- **With `features.run_tracing` on, a run placed on a runner that cannot carry its trace starts without call
  tracing** (rc.12) instead of failing with `runner_proxy_setting_unsupported`, and a `run.trace.drop` row names the
  cause. A revive or move of a traced run onto such a runner is still refused.
- **An 0.11.0-rc.11 runner no longer carries traced runs** (rc.12): a runner carries trace only when its caps also name
  the proxy image it proved trace on (`trace_proxy_image`). Upgrade the runner, and later runs on it are traced.
- **An Azure DevOps run has the Azure CLI signed in** (rc.12): a run on an Azure DevOps Services `entra` row gets an
  `~/.azure` profile and a token cache whose Azure DevOps token is an inert placeholder, and the proxy answers the
  tenant's public sign-in document on `login.microsoftonline.com` and refuses every token request there. A run whose
  policy allows or denies `login.microsoftonline.com` is unchanged, and so is a `via_org` run, a run whose governance
  profile or the Wardyn boundary withholds it, and a run whose runner or proxy image is not known to support it. In
  rc.12 a server proxy image gets no sign-in unless it is provably the release's, which a mirrored or digest-pinned one
  never is; from rc.13 a digest-pinned mirror copy does, once the server has read the mirror's manifest. A run that
  reached the real host through first-use approval now needs it listed in its policy.
- **Java sandboxes use the run's proxy in forked JVMs** (rc.12): where `JAVA_TOOL_OPTIONS` gains the trust store, it
  also gains the run's proxy properties. For the old behaviour, name a proxy property in `JAVA_TOOL_OPTIONS`,
  `JDK_JAVA_OPTIONS` or `_JAVA_OPTIONS`, and Wardyn adds none; `WARDYN_SANDBOX_JAVA_TRUST=false` drops both.
- **Recorded Kubernetes runs keep their command output as `stdout`** (rc.12), streamed while the run runs, where it
  read `source` `recording` after the run ended. The output also sits unmasked in the agent container's log on its
  node until the pod is deleted, readable with `pods/log` on the namespace, and a cluster log collector may ship it
  off the node and keep it after the pod is deleted. For the old source, a policy sets
  `recording_output: recording-only` (rc.13), which also keeps the output out of the container log; a run that cannot
  start that way is refused (`recording_only_refused`). An image with a pre-0.11.0-rc.12 recorder cannot stream
  recorded stdout. Update older `WARDYN_AGENT_IMAGES` refs, and rebuild pre-wrapped images built on an older
  agent-base. A usable terminal recording can still supply output after exit. See [streaming output](https://github.com/cjohnstoniv/wardyn/blob/v0.11.0/docs/operations/streaming-output.md).
- **A recovery rehearsal that passed before can now end `incomplete` (exit 5)** (rc.13), when a drive home its
  allocations or run holds name is not in the set, or when the manifest was taken by an earlier release (it has no
  `drive_homes_named`). Take the manifest again with this release.
- **The full image no longer ships `~/.m2/settings.xml`** (rc.13): it adds its proxy default (`wardyn-proxy:3128`, ids
  `wardyn-http` and `wardyn-https`) to Maven's packaged global settings, so a derived image that edits
  `/home/agent/.m2/settings.xml` must create it first. A run whose workspace scan found Maven or Gradle, or that has no
  scan, gets a `~/.m2/settings.xml` naming the run's proxy where none exists, and Maven's requests then go through the
  run's proxy. An existing `~/.m2/settings.xml` stops Wardyn creating that file, but on the full image the global proxy
  entries still apply unless that file overrides the ids `wardyn-http` and `wardyn-https`.
- **`detect_secret_patterns` also scans for the 217 gitleaks v8.30.1 rules that apply to text** (rc.13). A block-mode
  policy blocks on exactly what it blocked before, plus the new prefixed provider tokens and keys. The
  keyword-then-value and generic rules report at the new level `info`, which blocks only when a policy sets
  `block_min_severity: info`. That holds for a finished scan: a span with more than a rule can judge is an incomplete
  rule pass, which blocks in block mode when the rule's severity is at or above `block_min_severity`, whatever
  `on_scanner_error` says, so a request can be refused with no confirmed finding.
- **Template fields, extra gateway headers and image records also refuse providers' prefixed tokens** (rc.13). A value
  stored before this release that the old catalog accepted and a prefixed token matches is refused when it is next
  saved, and an extra gateway header at proxy start.
- **Links between Wardyn components require a hybrid post-quantum key exchange** (rc.13): wardynd's internal listener,
  each proxy's control calls, the proxy's decision-sink session with `wardyn-runnerd` and a replica's peer dial refuse a
  peer that negotiates none. Runners and proxies from v0.10.1 on offer one by default; a peer built with an explicit
  classical-only group list is refused.
- **The SSH gateway no longer offers `diffie-hellman-group14-sha1`** (rc.13). Under `GODEBUG=fips140=on`, the `-fips`
  image's default, x/crypto offers no `curve25519-sha256` or `diffie-hellman-group14-sha256` either.
- **A redirect URL with userinfo, a query string or a fragment is refused on save, and a stored one is no longer
  used** (rc.13). A run goes on without that redirect's mirror, config files and token, and such an ecosystem row's
  public registry hosts are denied on every run, even under `allow_all_egress`. Save the redirect again with a plain
  URL to repair it, and rotate any registry credential you ever put in a redirect URL. A `wardyn site-config set` file
  or an MDM file that still holds such a URL is refused whole on every apply until it is changed.
- **Inside a task, a repository's own `user.name` and `user.email`, and the home's global ones, now name the commit
  author** (rc.14) instead of the run's person. The run's person stays the default author, written at the start of
  git's XDG file instead of `GIT_AUTHOR_*`, and the committer stays the run. A Windows VM is unchanged. Exec and SSH
  sessions and a macOS desktop session's Terminal still get `GIT_AUTHOR_*`, and so does a macOS VM where
  `XDG_CONFIG_HOME` is set, or where git's XDG config is a link or too large to clean and Wardyn needs to add a missing
  author setting; there the run's author still wins.

### Known issues

These rc.11 known issues are still open in this release.

- Kata (CC3) with the agent-sandbox backend has two limits. A Kata node must set `disable_guest_empty_dir = true`, or
  `disk_mib` is not enforced. An exec that writes to stdin and then closes it loses the output that follows the close
  (Kata 3.32's shim); Wardyn's own execs that send no input start with no stdin and keep all their output.
- A runner's labels do not choose or restrict where a run is placed in this release, and pools have none, so a pool
  cannot be chosen or required by a label.
- With the Kubernetes agent-sandbox runtime (`k8s.agentSandbox.enabled`), the hold that starts a run's extra containers
  only after the proxy has confirmed the run's policy does not apply yet: that backend cannot hold the agent pod, so a
  deployment with `WARDYN_START_AFTER_READBACK=on` refuses a run with extra containers placed there with `422`
  `request_field_unavailable` (field `containers`) instead of starting it held.
- Re-signing AWS requests at the proxy on a person's own runner is on by default (`WARDYN_AWS_SIGV4_AT_PROXY`) and has
  not been verified end to end on a person's runner
  ([CREDENTIALS.md](https://github.com/cjohnstoniv/wardyn/blob/v0.11.0/docs/CREDENTIALS.md)).
- With more than one replica, each replica masks a list token staged on another at its next mask pass that reads the
  token. A pass that cannot read the token retries at the next pass, which runs every minute. List tokens never enter
  runs or runners. Masking on every replica at once is planned for 0.11.1.

## [0.11.0-rc.14] — 2026-12-06

### Added

- **The proxy image proof can read `k8s.proxyImage` on an Azure Container Registry (`<name>.azurecr.io`) with the pod's workload identity.** Only that repository is read; a read with it follows no redirect, and a login in the registry auth file wins. Whether a read uses the identity is decided on each read: a static entry for the registry in the auth file (basic or identitytoken) wins, and settings no read uses never stop the proof. The Helm value `imageAdmission.azureWorkloadIdentity` gives the pod that identity from `secretStore.azure.tenantId` and `clientId` without Key Vault. It controls the projection, not the read: a Key Vault workload-identity install that already supplies the tenant, client and token gets the same proof identity with `false`. Give the identity `AcrPull` (Container Registry Repository Reader in ABAC mode). For a private mirror that requires authentication outside `<name>.azurecr.io`, including a custom domain, configure a static registry credential.
- **A macOS VM run's refusals of Apple's background service hosts** (`deploy/macos-guest/boot-hosts.json`) carry `dest_category: apple_system_service`, and `GET /audit` and `GET /audit/export` take `?exclude_dest_category=apple_system_service` to leave them out. The default view is unfiltered. It is a destination filter, by destination and refusal class: a task's own refused request to a listed host, an explicit deny of a listed host you also allow, and a default-deny of a listed host on a port your allow does not cover are tagged and left out the same. A named vmnet relay drop of a listed host is tagged only for `not-http`, `first-flight-timeout` and `tunnel-limit`; a missing or mismatched SNI and a Host mismatch may be a spoof and stay in view.

### Changed

- A run with no image builder whose digest-pinned image is not registered as a prewrapped base image is now told how to register it, on both the direct and the workspace path.
- Inside a run, git's commit author is now the run's person by default, written at the start of git's XDG file instead of `GIT_AUTHOR_*`. `~/.gitconfig`, a `[user]` or `[include]`/`[includeIf]` work identity in either global file, and a repository's own `user.*` now win over it, and the committer stays the run. On a kept Mac the scrub removes the author settings Wardyn wrote unless they were changed, and now also removes git routes from `~/.config/git/config`. Known limits: exec and SSH sessions, and the Terminal of a macOS desktop session, still get `GIT_AUTHOR_*`; a Windows VM is unchanged; on a macOS VM where `XDG_CONFIG_HOME` is set, the run's author stays in `GIT_AUTHOR_*`, as before, and also where git's XDG config is a link or too large to clean and Wardyn needs to add a missing author setting.

### Fixed

- macOS VMs: a base whose Command Line Tools install found no software-update offer no longer waits for a person. A base whose Tools already work keeps its harnesses. While serving, and only on AC power, the runner asks for a tools update again 1 minute after the try that found no Command Line Tools, then 2, 4, 8 and 16 minutes and from then on every 30 minutes after its previous ask (never while a prepare, tools update or edit of this runner runs). A runner restart resets this backoff, so the next check retries once at least 1 minute has passed since the last recorded try. A retry that again finds no offer leaves the base and its derived bases as they were. `wardyn-runnerd macos-vm status` names `macos-vm update-tools` as the way to try at once.
- macOS VMs: a drive's agent config (`agent_config: true`) installs on a macOS VM run. The run's CA files moved from the agent's `~/.wardyn` to `/private/var/wardyn/trust`, root's, and every CA variable names them there; a rolled-back runner's CA is taken into the trust directory too. `~/.wardyn` is now the agent's own folder. The guest refuses to start a run when `/`, `/private` or `/private/var` cannot be searched by the agent account. A base or kept machine whose guest agent is older still gets the CA at its old path until its tools update.
- An audit row whose data holds an encoded NUL (for example a refused request whose path has one) is now stored. Both the text columns (target, actor, source IP) and `data` are sanitised: each NUL becomes U+FFFD, and in `data` every string value and member name is cleaned at any depth. The places are listed as `target`, `actor`, `source_ip` and `data/<json pointer>`. In an object the list goes under the first free member name (`sanitized`, `_sanitized`, `__sanitized`, and so on). Where `data` is a non-null scalar or an array it keeps its shape and gets no list. Where `data` is JSON null or absent and a text column changed, the row gets an object `{"sanitized": [...]}`. A member name that collides after the replacement keeps both fields (`name�#2`). Data that is not exactly one valid JSON value is not rewritten and is refused by the store as before. The target's length limit applies after the replacement. A target already cut to the length limit (509 to 512 bytes of valid UTF-8 and the marker) is not cut again when a refused row is replayed; a federated row whose target is over the limit by any other shape is still refused. Rows with no NUL are unchanged. Audit sinks receive the stored form.
- A run whose sandbox ended with no usage reading reads `usage: {memory_unmeasured: true, final: true}` instead of no `usage`, with no `source`, `cpu_seconds`, `peak_memory_bytes` or `sampled_at`. A run that reached `RUNNING` counts once in `wardyn_run_usage_unmeasured_total`, never as a CPU sample. This holds for a run on the server's own substrate (Docker or Kubernetes) with usage on that reached `RUNNING`, however it ended (operator or lease kill, idle and age stops, containment, a strict outage end, recovery), or that ended through the end-of-run read, once the server has seen that substrate answer a usage read since it started. A run killed while still `STARTING` keeps no `usage` unless its end read the sandbox. A remote runner's run gets it only when the runner answered the read at the end. A runner's run whose end read failed, timed out or was interrupted (a runner that is offline, unregistered or too old counts), a substrate with no sampler, a cluster with no metrics API, usage off and a macOS VM run get no such mark and keep only an earlier reading, if any. A local run that reached `RUNNING` is not in that list for a failed or interrupted end read: where its substrate is known to report, the sweep marks it later. A genuine CPU-only sample is unchanged.

### Defaults changed by this upgrade

- Inside a task, a repository's own `user.name` and `user.email`, and the home's global ones, now name the commit author instead of the run's person.

## [0.11.0-rc.13] — 2026-12-04

### Added

- **A post-quantum page**, [docs/POST-QUANTUM.md](docs/POST-QUANTUM.md): one row per link with its configured policy, the evidence observed for it and the classical parts that remain, the FIPS limits, the policy knobs and an FAQ. A parity test fails when the page and the posture list name different links.
- **Pod hardening on Kubernetes, all opt-in.** Defaults are unchanged.
  - `k8s.userNamespaces.enabled` (`WARDYN_K8S_USER_NAMESPACES`; not live-qualified by the project, the operator qualifies it): CC1 agent and proxy pods run with `hostUsers: false`, after a boot probe pod shows the node runtime, its filesystem and the volume types a run uses support it. A failed probe refuses to boot; a run whose drive's storage class fails its own probe is refused. Not offered with the SPIRE mount. See [Pod hardening](docs/operations/k8s-pod-hardening.md).
  - User namespaces: each architecture limit and drive storage class (and the RuntimeClass, where a run has one) is its own probe, and a pod is held, by node name, to the node its probe passed on. That is one node until more are probed; `k8s.readNodes` lets a gone node be re-probed. A moved run gets the same decision as a new one.
  - `k8s.readOnlyRoot.enabled` (`WARDYN_K8S_READONLY_ROOT`): a read-only root filesystem on an agent image verified for it, matched by its digest. No shipped image is verified in this release, so the setting changes no pod yet; the standard agent images remain follow-up work.
  - `k8s.readNamespaceLabels` (`WARDYN_K8S_READ_NAMESPACE_LABELS`): the setup status's `k8s_pod_security` row names the runs namespace's Pod Security level and warns on none or `privileged`.
  - The setup status also shows `k8s_user_namespaces` and `docker_userns_remap`, the Docker daemon's userns-remap state, which Wardyn only reads.
- **An embedded OPA egress engine, off by default.** `WARDYN_POLICY_EVALUATOR=opa` makes each proxy decide a host's verdict and whether a method passes with a Rego bundle compiled into it, evaluated in the proxy process. The port rule, host rules, the private-IP guard, first-use approval and credential injection stay as they are, and unset or `builtin` changes nothing. The bundle is fixed when the proxy starts and its version is on every decision row it writes (`policy_version`). It is spool record version 3, as are the per-leg TLS groups: a runner's proxy writes either only while the runner's organisation stores version 3, so upgrade the organisation first, then its runners. Before rolling wardynd back below 0.11.0-rc.13, end every runner-hosted run and keep its runner connected until the run's exit has reached the organisation; a runner sends a run's exit only after the run's whole backlog. A run still live when wardynd stops keeps writing version-3 rows, and its runner holds them, and the run's exit, until wardynd is upgraded again. Confirm the drain run by run: let each run end on its own and look for its `run.complete` row, which carries the exit's `exit_code` and `generation` (a failed run writes one too); for a run an operator already stopped there is no such row, so someone with database access looks for its `runner_execution_exits` row by `run_id` and `generation`. The runner's log warning `holding a run's audit replay` shows only a run held for a record the organisation cannot yet store, so a quiet log confirms nothing. A drain you cannot confirm this way is unconfirmed: put off the rollback, because it may lose the held rows, which stay on a runner's disk and never reach the organisation if it does not reconnect. A live egress deny is read first, and an evaluation that fails or gives no answer is denied.
- **gVisor runtime monitoring for Wall runs on Docker** (`features.gvisor_monitor`, off by default). With it on, a
  `CC2` container run runs on the operator's traced runtime `runsc-trace`, whose static trace session streams gVisor's
  trace points to `wardyn-tetragon-ingest` (`WARDYN_GVISOR_MONITOR_SOCKET`). Points become `kernel.process.exec`,
  `kernel.network.connect` and `kernel.file.write` rows with `data.stream` `gvisor`. Per-run attribution of those
  events is not qualified in this release, so they are operator-level rows with no run: they carry the container id the
  stream named in `data.claimed_container`, as an unverified claim, and none of the point's own text (no binary path,
  arguments or file path; a connect keeps its destination IP and port). Coverage rows come from upstream signals only: `kernel.gvisor_monitor.connect` (live, the
  sink connection is open), `kernel.gvisor_monitor.drop` (partial, runsc's dropped count) and
  `kernel.gvisor_monitor.disconnect` (lost, the connection closed while the container runs); they are per run and carry
  `data.binding` `claimed`, a claim and not proof of which sandbox a stream is. The run's
  `kernel.sensor.bypass` row stays, now written for such a run on every deployment, and carries `gvisor_monitor`. A
  run that asks is never started or moved untraced: where `runsc-trace` is not registered, on Kubernetes and on an older
  runner, a create fails with `gvisor_monitor_unavailable`, and a move fails with `move_create_failed`, its message
  naming the cause. The dispatch reads the site configuration once and that read decides the ask; a dispatch that cannot
  read it is refused. Only the run's agent container is traced: its MCP server sandboxes are not. A receiver restart writes `lost` for the runs it can no longer hear; one restart can write it twice for a
  run, so treat repeats as one.
  See [gVisor runtime monitoring](docs/operations/gvisor-runtime-monitoring.md).
- **A GitHub push ruleset can show up as evidence on a push.** With `WARDYN_PUSH_FORGE_RULESETS=on`, a brokered GitHub push under `push_rules.deny_paths` reads the repository's push rulesets (read only; Wardyn writes none) and, when an active ruleset with an empty, visible bypass list on a private or internal repository spells a `deny_paths` entry in its `file_path_restriction` rule, puts the ruleset id, the repository and the time it was observed on a `brokered:git:forge-ruleset` row for the push. The GETs a push makes to read them stay on its `brokered:git:forge-read` row, written whether they found a ruleset, found none or failed, and a push served from a read reused within a minute makes none. A read that covers only the first page of 100 rulesets or the first 10 push rulesets is recorded as incomplete: no match was observed among the inspected rulesets, and the other entries are unknown, not Wardyn's rules alone. The pack parser still decides every push. The setup checklist's ref-ruleset detail also names such a ruleset.
- **Opt-in Azure key wrap without RSA (not live-qualified by the project; the operator qualifies it).** `WARDYN_AZURE_KEK_KEY` can now name an oct-HSM AES-256 key in Key Vault Premium or a Managed HSM, and `WARDYN_AZURE_KEK_SIGNING_KEY` an EC P-256 key (ES256 only; an HMAC binding is not offered). The wrapping key must be kty oct-HSM; a generic oct key is refused. A new wrap is `wardyn/kek/azurekv/v2` (A256KW) under the same signed row binding; an 0.11.0-rc.12 or earlier wardynd refuses a `v2` row, so do not roll back past this build once one exists. A Managed HSM key id asks Entra for the Managed HSM audience. `WARDYN_AZURE_KEK_KEY_PREVIOUS`, `WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS` and `WARDYN_AZURE_CLIENT_ID_PREVIOUS` name the old pair, read-only, so rows under it stay readable until `wardynd -rewrap` moves them in one all-or-nothing run. Backups taken before the move stay RSA-wrapped. The Helm chart carries the three previous settings as `kek.azurekv.keyPrevious`, `kek.azurekv.signingKeyPrevious` and `secretStore.azure.clientIdPrevious`, off by default. One previous pair moves the credential pair only; a platform pair has no RSA-to-oct move yet. An RSA key on a Managed HSM stays accepted. `/setup/status` shows `kek_wrap_quantum_vulnerable` until no RSA or unclassifiable row remains, the inventory read succeeds, and the link that carried a wrap or unwrap to the key service is observed to negotiate a hybrid group (the link wardynd itself holds: behind a TLS-terminating proxy it is the hop to the proxy). The operator checklist is in `docs/operations/azure-oct-hsm-kek.md`.
- **Each egress row of a terminated tunnel records the key-exchange group of both legs** (`agent_tls_group`, `origin_tls_group`), per connection; an opaque tunnel records `unknown`. A runner-hosted run's spooled rows carry them from spool record version 3, only once the runner's organisation stores it: upgrade the organisation first, then its runners, or the rows go without them.
- **`egress.tls.post_quantum: require`** (`PUT /governance/egress-baseline`, field `tls_post_quantum`) refuses every origin the proxy cannot see negotiate a hybrid group: opaque CONNECT tunnels before their dial (`policy:post-quantum`), classical origins during their handshake and plain-HTTP origins before their dial, each with a 403 and a `policy:post-quantum` row. Only hosts the proxy terminates stay reachable over CONNECT. The default, `report`, only records. A runner older than this release is refused such a run. The setting binds an MCP server's own sandbox proxy too; a proxy older than this release refuses that config, so the sandbox does not start. A write that omits `tls_post_quantum` (the console's host-list edit, a change held before the field existed) keeps the stored setting; only an explicit `report` lowers it. A run whose site configuration cannot be read is refused on every placement (`roster_unreadable`), and a runner that cannot prove its proxy image enforces `require` is refused such a run (`runner_proxy_setting_unsupported`). wardynd or a runner can also prove a digest-pinned mirror copy by its release content, as the mirror entry under Fixed describes. On this server's own substrate a `require` run, its revive (a live egress edit that remakes the run's proxy is one, and answers 409, or 503 when the site configuration cannot be read), a move onto the server (409) and its MCP sandboxes need the configured proxy image proven: a release tag of this release or later, or a proxy image digest the release build was stamped with (`post_quantum_proxy_unproven`). A revive, a move or an MCP restart raises a run stored under `report` to `require` when the organisation now requires it, and never lowers it. An MCP server whose kept config cannot be read is not remade.
- **The SSH gateway names its key exchanges**: `mlkem768x25519-sha256` first, and no X25519 exchange under `GODEBUG=fips140=only`, where a client that picked one used to fail its handshake. `WARDYN_SSH_POST_QUANTUM=require` offers the hybrid alone; a FIPS build refuses it at boot. The hybrid exchange is tested against the x/crypto client; the OpenSSH interop test runs where ssh(1) 9.9 or later is installed.
- **`GET /post-quantum/posture` and a Post-quantum section in `wardyn doctor`** list each Wardyn link with its configured policy, how its key-exchange group is observed and its certificate or signature algorithm, flagged when classical. The audit checkpoints and the Azure key wrap are listed as capabilities. It reads nothing but what the process already knows, and needs the administrator or `security_admin` tier.
- **Hybrid audit checkpoints.** Audit checkpoints can now be signed with Ed25519 and ML-DSA-87 together (FIPS 204, Go's `crypto/mldsa`). Such a checkpoint is `wardyn-audit-checkpoint/3`: it names its algorithm set in the signed bytes, carries both signatures over those bytes, and is signed under a hybrid kid. A new boot key, `wardyn-audit-receipt-hybrid-key`, holds the ML-DSA-87 seed. The first start makes it, endorsed by the Ed25519 key already pinned. Where the build can sign ML-DSA-87, every rotation makes a new pair, endorsed by the outgoing key and, once that key has a pair, by the pair's ML-DSA-87 half too. `/3` is written only while every live replica can sign it, which each replica reports in `audit_signer_capabilities` (migration `0465`). FIPS replicas sign `/2` only. `wardyn audit keys` serves `wardyn-audit-keys/2` once a hybrid key exists, and `--pinned <file>` writes the download only if it extends the earlier file. `wardyn audit verify --require-hybrid-from <seq>` fails a `/2` written after a `/3` (`hybrid_required`). Use it only for checkpoints written once `WARDYN_AUDIT_REQUIRE_HYBRID` is set on every replica. A hybrid kid never validates a `/2` (`alg_mismatch`). `WARDYN_AUDIT_REQUIRE_HYBRID` signs no `/2` at all, and is refused at boot in FIPS mode. `checkpoint/2` and `keys/1` stay readable.
- **Kernel enforcement on Kubernetes, opt-in.** A policy's `kernel.enforce: on` gives a CC1 run on the server's cluster its own Tetragon policy on its agent pod, with `k8s.kernelEnforce.enabled` (`WARDYN_K8S_KERNEL_ENFORCE`) and the ground-truth sensor on. Wardyn's own verifier, in the wardyn-proxy image, checks the policy enforces before the run starts; the run is stopped, and its pod deleted, if enforcement goes away (`kernel_enforce_lost`). That stop assumes the agent cannot ptrace its gate: keep `kernel.yama.ptrace_scope` at 1 or above on these nodes and never grant the agent `CAP_SYS_PTRACE`; otherwise only a deleted policy is acted on, and where those node settings cannot be verified the loss stop is not assured there: leave `kernel.enforce` off. Exit 99 is fail-closed evidence of a lost check, not proof the policy was removed. Tested with Tetragon v1.8.0; other versions are untested. It runs on amd64 nodes only. Kubernetes: tested on 1.37.0; 1.30.0 refuses the CRDs (it reads their `return` field as a reserved word); other versions are untested. One action ships, "direct loader exec denied", recorded as `kernel.enforce.blocked`; it does not prevent loader use. A run that cannot have it (CC2, CC3, a VM, Docker, a runner, a run with run inputs) is refused with `kernel_enforce_refused`. See [kernel enforcement](docs/operations/kubernetes-kernel-enforce.md).
- **A policy can keep a recorded Kubernetes run's terminal output out of the container log.** `recording_output: recording-only` (default `stream`, unchanged) stops `wardyn-rec` copying the output to the agent's container log, so the node's log, `pods/log` readers and cluster log collectors see none of it. For a task run, `GET /runs/{id}/output` serves it from the run's recording, `source` `recording`, `incomplete`, under the recording's grant, erasure and mask rules: the source 0.11.0-rc.12 replaced, which this setting restores. A ceiling's `recording-only` is a minimum. Only a recorded container run on the server's cluster or on a Kubernetes runner that advertises it starts this way; placement passes over any other target, any other run, the Docker substrate and an older runner included, is refused at dispatch (`recording_only_refused`), and a move or a revive goes only to a runner that still advertises it. A run that streams is not revived once its owner's profile requires `recording-only`. It covers the terminal output the launcher routes through `wardyn-rec`. See [`recording_output`](docs/POLICIES.md#recording_output).

### Fixed

- **A recovery rehearsal no longer passes with a drive home missing from the set.** The manifest listed only the homes copied into the set and marked a drive missing only when none of its homes was there, so a team drive with its team folder copied and a portal's folder left out passed. The manifest now lists each home the drives' allocations and run holds name (every portal's and team folder, a person's allocation's home override, a member drive's own home, and each Docker volume or `k8s_pvc` claim a run held) and records each one not in the set by drive and home, and the rehearsal ends `incomplete` (exit 5) naming it. The report's new `backend_coverage` is always `unknown`: a home that no allocation or run hold names is not checked: a person's home on a drive allocated to a group or without a home override (only a run's hold on a Docker volume or `k8s_pvc` claim names one, from 0.11 and until the run is pruned; a `host_path` or `k8s_pvc_static` drive has none), one left by a removed or re-pointed allocation, or by a team drive used while team drives were off. A manifest taken by an earlier release, or one whose holds or team drives switch could not be read, is `incomplete` too: take the manifest again with this release.
- **A Kubernetes task run that prints nothing for minutes keeps what it prints last.** The copy of the agent's log into the run's output followed one log stream, and a stream that ended while the agent ran on, as one closed during a long silence can, ended the copy there: a task that printed its whole answer in its last second stored `stdout` `incomplete` without it. A stream that ends before the agent has exited is now opened again from the log's start and read on past what was already copied, once the bytes read again match those copied (by digest), and an exited agent's log is read to its end without following, for recorded and unrecorded runs and for a server that adopts a live run. A log the kubelet rotated before the copy finished reads `incomplete`, as an unrecorded run's did not always: a read then holds only the newest file, which cannot show the copy reached the log's end. A run whose pod is deleted before its log is read to its end, as a killed run's can be, now reads `incomplete`, also when the pod went before the first read; such a run could read complete. When a recorded run's `stdout` still ends `incomplete`, its recording fills the row once uploaded, or at a read, if the recording's output begins with every byte of the row, in the same mask scope, and goes on: the row then reads `source` `recording` and `incomplete`, as every row recovered from a recording does, and the recording's access, erasure and masking rules apply to it. A complete capture that arrives later, such as the one a replica that took the run over writes, still replaces it (`replaced_incomplete`); a row recovered from a recording that filled no `stdout` is never replaced by a later `stdout` capture (migration `0468` marks a filled row). A `run.output.finalize` row now tells a copy that ended in an error (`step` `copy`, `copy_error`) from one still open at the drain barrier (`step` `drain`).
- **Wardyn writes the run's proxy into Maven's `settings.xml`.** In the reported case, Maven 3.9 with its native transport did not use the JVM proxy options in `MAVEN_OPTS`, so a run's generated `~/.m2/settings.xml`, which named the mirror and no proxy, left `mvn` unable to resolve the mirror's host; a proxy entry for `http` alone did not serve an `https` mirror either. Wardyn now writes the run's proxy into that file for `http` and for `https`, with the hosts `JAVA_TOOL_OPTIONS` leaves direct and no credential. With no mirror, a run whose workspace scan found Maven or Gradle, or a run with no workspace scan, gets a `~/.m2/settings.xml` holding only the proxy, created only where none exists and never replaced; an image's or user's own `~/.m2/settings.xml` and `$MAVEN_HOME/conf/settings.xml` are left alone. The full image now adds its proxy default, for `http` and `https`, to Maven's packaged global settings instead of writing `~/.m2/settings.xml`, keeping the rest of that file, including the mirror that blocks plain-http repositories, and using the same proxy ids, so a run's own default overrides it. A user's own `~/.m2/settings.xml` with no proxy still relies on that global default, which names `wardyn-proxy:3128`; on a deployment with another sandbox proxy URL, that user adds the proxy themselves. A Maven that `mvnw` or SDKMAN brings has its own global settings and reads only the user file. The mirror's file is rendered by the server and reaches every image. The Maven Central file is written inside the sandbox by `agent-run`: Wardyn's images of this release and images Wardyn wraps with this release get it, and a pre-wrapped Kubernetes image gets it only once rebuilt from this release's agent-base. Checked with Maven 3.9.9 in containers through a stand-in proxy; a Kubernetes run through `wardyn-proxy` to an organisation's mirror is not yet tested.
- A proxy image copied into an organisation's mirror is accepted as the release's by its content. A runner proves a copy pinned by digest when its manifest's image config digest is one the release stamped into the runner, which a mirror's pull and push of one platform keeps, so traced runs, run inputs and the Azure CLI sign-in work on a mirror that rewrites manifests. Only a manifest is read; a tag-only reference, an unreachable registry, an index that lists another image and a rebuilt image stay refused, and the log names the rule or the cause. The release builds the proxy image first and stamps its digests and image config digests into wardynd, the Kubernetes runner image and the wardyn-runnerd binaries, so a server whose proxy image is a digest-pinned mirror copy gives an Azure DevOps run its `az` sign-in once the server has read the mirror's manifest. A runner can read a mirror that needs a login with the registry credentials file named by `WARDYN_REGISTRY_AUTH_FILE`, used for that image's manifests only. The proof reads an index's every entry before setting any aside, requires every image it lists to hold a release config (and the runner's platform to be listed), and refuses an index that lists a platform twice (variant included), an entry with no platform, an entry that is not an image manifest, or a manifest whose type and fields disagree; only an attestation entry is left out. A runner moved to another proxy image, of any kind, stops reading the earlier image's mirror. The release refuses a proxy image that does not hold exactly one linux/amd64 and one linux/arm64 image.
- **A streamed Anthropic call that ends with `data: [DONE]` is counted.** A gateway that frames every stream as a chat stream sends that line after `message_stop`; the meter read it as a malformed event and left the call uncounted (`parse_error`). It now ends the stream, and the usage read before it stands. A non-streamed call and a stream without the line are unchanged.
- **A model gateway refused on a person's own runner says what to do.** A key or `custom_endpoint` provider with a base URL still runs only on your organisation's remote-hosted runners, because the gateway is the organisation's network and is never sent. The refusal (`placement_credential`) now names the vendor hosts the run would reach and says to use a remote-hosted runner or a provider that calls the vendor directly, where it read `ProxyConfig.LLMUpstreams: credential variant has no permitted local rule`.
- A macOS base the guest agent refuses for good (for example a `file` item whose step tools mode does not allow) is tried once and then shown as `failed`, naming the refused item and the guest's reason, in `wardyn-runnerd macos-vm status` and on the runner's page. `status` printed `rebuilding`, and runnerd tried the base again after every restart and every tools update of Standard. The refusal is kept in `derive-failed.json` in the VM directory, and a change to the base's install list or to Standard's guest agent clears it for one fresh attempt. Any other failure is derived again without a restart, after 1 minute and then twice as long each time, up to 30 minutes.
- **A run on a registered runner is no longer refused for the server's own runs-namespace quota.** The capacity check at create, at preflight and before a waiting run starts read the ResourceQuota of the server's own cluster for every run, so a full runs namespace refused a run bound for a person's own runner or an organisation runner (`422` `namespace_quota_exceeded`), and room there could make such a run look like it fits. The check now judges only a run placed on one of this server's remote-hosted runners; a run a registered runner may take, a waiting run included, gets no quota refusal and no quota advisory, and that runner's own admission and limits decide.
- **An Azure Key Vault secret write is confirmed before Wardyn relies on it.** A Set Secret call answered 404, or 2xx with an id that does not name the secret and a version, was read as success: the save retired the older versions and recorded a pointer to a secret that was not written, and a move to Key Vault replaced the stored ciphertext with it. A save or a move now fails unless Key Vault answers with an id naming the secret and a version; when no attempt returns a qualifying Set response, Wardyn leaves the earlier versions enabled and keeps the row pointer or local ciphertext. A write with no qualifying response may already be served from the current secret; even after a later save succeeds, an unanswered earlier attempt can still change the value if it commits to that same secret.
- **A redirect's `from` and `to` take no userinfo, query string or fragment.** A save with one is refused by the field and the part (`to contains credentials`, `to has a query string`), never by echoing the URL. A stored redirect that has one is not carried into a run, an export, a probe or a `site_config.write` row. Registry authentication stays in `token_secret_ref` or `token_integration_ref`.
- **A Kubernetes task run whose agent was killed says why, and shows its exit code.** The run ended `FAILED` with no `failure_hint` and no exit code; only the `run.complete` audit row had the code. It now reads `OOM killed` when the container's status says `OOMKilled` (and only then), `exit code 137 (killed by signal 9)` for any other 137, and `exit code N` for any other non-zero exit. These are the Docker runner's `OOM killed` and `exit code N`, plus the signal for 137. This holds on the server's own cluster and on a registered runner that uses the Kubernetes substrate; a runner from before this release sends no reason, so its runs read their `exit_code` only, and a runner sends the reason only to an organisation whose connection says it reads one, so a runner keeps delivering its exit through an organisation rolled back to an earlier release (the organisation accepts the exit with no reason; rolled back to 0.11.0-rc.12, the code is in the `run.complete` audit row only, since that release's run API has no `exit_code` field). A later reason that names the cause (a model refusal from the recording, a Bedrock fault, an Azure DevOps sign-in failure) replaces a bare `exit code N`, never `OOM killed`. `GET /runs/{id}` and the Go client's `GetRun` serve the run's `exit_code` (migration `0466`), stored by the same write that moves the run to its terminal state, so it is never lost between the two. It is absent for a run still going and for one that ended with no exit of the agent's own seen: a kill, a sandbox that vanished, or an agent that exited 99 when its kernel policy was lost or the run's policy record could not be read. The agent's exit 0 is `0`, not absent.

### Defaults changed by this upgrade

- **A recovery rehearsal that passed before can now end `incomplete` (exit 5).** It does when a drive home its allocations or run holds name is not in the set, or when the manifest was taken by an earlier release (it has no `drive_homes_named`). Take the manifest again with this release. A named home with nothing to copy (never created, or reclaimed while its runs are kept) also reads as not in the set.
- **Maven's proxy moves into `settings.xml`.** The full image no longer ships `~/.m2/settings.xml`: it adds its proxy default (`wardyn-proxy:3128`, ids `wardyn-http` and `wardyn-https`) to Maven's packaged global settings, so a derived image that edits `/home/agent/.m2/settings.xml` must create it first. A run whose workspace scan found Maven or Gradle, or that has no scan, gets a `~/.m2/settings.xml` naming the run's proxy where none exists, and a Maven mirror's file names the proxy too. Maven's requests then go through the run's proxy and show in its decisions. An existing `~/.m2/settings.xml` stops Wardyn creating its proxy-only file, but on the full image the global proxy entries still apply unless that file overrides the ids `wardyn-http` and `wardyn-https`. Which images get the run's file, and what is tested, is in the Maven entry under Fixed.
- **`detect_secret_patterns` also scans for the rules of gitleaks v8.** Wardyn's own secret-format catalog is
  kept exactly as it was, and the 217 gitleaks v8.30.1 rules that apply to text (MIT; the rule file is vendored
  unmodified under `internal/contentscan/gitleaks/`, and the gitleaks module is not a dependency) now run beside
  it, honouring each rule's configured entropy floor and allowlists as gitleaks defines them. A finding names its rule
  (`regex:<rule id>`), and a rule that matches a format the old catalog had keeps the old id (`aws-access-key-id`,
  `github-pat`, `slack-token`, `slack-webhook`, `google-api-key`, `stripe-key`, `private-key-pem`, `jwt`).
  Severity per rule: a provider's prefixed token is `high`, a private key `critical`, an old-catalog format its old
  level, and every other rule (the keyword-then-value and generic ones, such as `generic-api-key`,
  `curl-auth-header` and `curl-auth-user`) the new report-only level `info`. **A block-mode policy blocks on
  exactly what it blocked before, plus the new prefixed provider tokens and keys.** Report-only findings are
  audited but never block at `block_min_severity` of `low` or above, and the default is `low`. A policy that wants
  them to block sets `block_min_severity: info`. Findings stay content-free: rule id and span, never the value.
- Template fields, extra gateway headers and image records refuse the same formats as before plus one pinned list
  of providers' prefixed tokens (GitLab, Anthropic, OpenAI, npm, PyPI, SendGrid and others). A value stored before
  this release that the old catalog accepted and a prefixed token matches is now refused when it is next saved, and an extra gateway header at proxy start;
  the keyword-then-value and generic rules never refuse a stored field. A real token behind any number of
  placeholder tokens up to 4096 of one rule in a single span is found at its own position; a span with more than
  a rule can judge is refused by those fields, and a prompt scan records it as an incomplete rule pass
  (`scan_incomplete` and `incomplete_rules` on the `llm.scan.*` row, `skip_reason` `rule_scan_incomplete`) that
  blocks in block mode when the rule's severity is at or above `block_min_severity` (whatever `on_scanner_error` says) and otherwise follows `on_scanner_error`, never as a clean span. The rule-file importer stops on any key, type or selector it
  does not evaluate, so a gitleaks upgrade that adds a predicate cannot be dropped silently.
- **Links between Wardyn components require a hybrid post-quantum key exchange.** wardynd's internal listener, each proxy's control calls, the proxy's decision-sink session with `wardyn-runnerd` and a replica's peer dial offer `X25519MLKEM768`, `SecP256r1MLKEM768` and `SecP384r1MLKEM1024` (in Go's FIPS mode the two `SecP` groups only) and refuse a peer that negotiates none, naming the refusal. Runners and proxies from v0.10.1 on offer them by default; a peer built with an explicit classical-only group list is refused.
- **The SSH gateway no longer offers `diffie-hellman-group14-sha1`.** Its key-exchange list is now explicit: `mlkem768x25519-sha256`, `curve25519-sha256` (and its `@libssh.org` alias), the NIST curves and `diffie-hellman-group14-sha256`. Under `GODEBUG=fips140=on`, the `-fips` image's default, x/crypto offers no `curve25519-sha256` or `diffie-hellman-group14-sha256`; see [Post-quantum](docs/POST-QUANTUM.md).
- **A redirect URL with userinfo, a query string or a fragment is refused on save, and a stored one is no longer used.** A run goes on without that redirect's mirror, config files and token, and such an ecosystem row's public registry hosts are denied on every run, even under `allow_all_egress`, rather than becoming direct access (a valid ecosystem row only takes them off the allowlist); each run whose allowlist names one records `run.artifact.redirect` with outcome `denied`, and the `artifact_repo` setup check warns. `GET /site-config` shows the URL with those parts removed and a `?redacted` marker, and a save that leaves the row as read keeps it as stored. Rotate any registry credential you ever put in a redirect URL: stored values and earlier audit rows are not rewritten. Save the redirect again with a plain URL to repair it. A `wardyn site-config set` file or an MDM file that still holds such a URL is refused whole on every apply until it is changed.

### Before you upgrade

- **Update `wardyn` before you verify a hybrid checkpoint.** An older `wardyn audit verify` fails every `wardyn-audit-checkpoint/3` with `bad_statement` and refuses a `wardyn-audit-keys/2` file. An 0.11.0-rc.12 replica writes no capability row, so while one is live every checkpoint stays `/2`. One that holds no database session when a `/3` is written stops signing at that row (`foreign_row`). So does a rollback to 0.11.0-rc.12 once a `/3` exists. Its Ed25519 key row is unchanged and still loads.
- **Register `runsc-trace` on each Docker host before turning on `features.gvisor_monitor.enabled`.** With it on, every `CC2` container run is started on the traced runtime `runsc-trace` and is refused with `gvisor_monitor_unavailable` where that runtime is not registered, on Kubernetes and on a runner older than this release; a run that asks is never started untraced. A dispatch reads the site configuration once, and that one read decides the ask; a dispatch that cannot read it is refused. Only the agent container is traced: the sandboxes of its MCP servers stay on the `CC2` class's own runtime (`runsc` by default). Write the trace session, register the runtime beside `runsc` and start `wardyn-tetragon-ingest` first, as `docs/operations/gvisor-runtime-monitoring.md` describes. The switch is off by default, so nothing changes until an operator turns it on.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0465_audit_checkpoint_hybrid` grants `SELECT, INSERT, UPDATE, DELETE` on `audit_signer_capabilities` to every role granted `EXECUTE` on `audit_append`, other than its owner. Without it a replica can neither write nor read the signing capability rows: every checkpoint stays Ed25519 only, and with `WARDYN_AUDIT_REQUIRE_HYBRID` set none is signed.

## [0.11.0-rc.12] — 2026-12-03

### Defaults changed by this upgrade

- With `features.run_tracing` on, a run placed on a runner that cannot carry its trace now starts without call tracing instead of failing with `runner_proxy_setting_unsupported`. Its proxy and sandbox get no trace context. A `run.trace.drop` row, a span in the run's trace, names the cause, and a `POST /runs` response warns. A revive or move of a traced run onto such a runner is still refused.
- **An 0.11.0-rc.11 runner no longer carries traced runs.** A runner now carries trace only when its caps also name the proxy image it proved trace on (`trace_proxy_image`), and an 0.11.0-rc.11 runner names trace without one. With `features.run_tracing` on, a traced run placed on it now starts without call tracing, with a `run.trace.drop` row whose cause is `runner_version`. A revive or move of a traced run onto it is refused. Such a run stays untraced. The `POST /runs` warning names the cause and says the run stays untraced unless its runner can carry trace when the run is dispatched. Upgrade the runner to 0.11.0-rc.12, and later runs on it are traced.
- **An Azure DevOps run has the Azure CLI signed in.** A run on an Azure DevOps Services `entra` row gets an
  `~/.azure` profile with one tenant-level account in the row's tenant, and a token cache whose Azure DevOps token
  is an inert placeholder. The proxy answers the tenant's public sign-in document on `login.microsoftonline.com`
  and refuses every token request there, with no allowlist entry and no connection to Microsoft. `az account show`
  succeeds, and `az rest --resource 499b84ac-1321-427f-aa17-267ca6975798` calls to the run's organisation are
  authorised as the person. Unchanged: a run whose policy allows or denies `login.microsoftonline.com`, one whose
  governance profile or the Wardyn boundary withholds it, a `via_org` run, and a run whose runner or proxy image is
  not known to support it. A server proxy image gets no sign-in unless it is provably the release's, which a mirrored
  or digest-pinned one never is (wardynd carries no release digests); a runner's mirror named by its release digest
  is. A run that reached the real `login.microsoftonline.com` through first-use approval now needs the host listed in
  its policy. A runner names the new `ado_cli_tenant` proxy setting.
- **Java sandboxes use the run's proxy in forked JVMs**. Where `JAVA_TOOL_OPTIONS` gains the Java trust store, it also
  gains the run's proxy properties (`-Dhttp.proxyHost`, `-Dhttp.proxyPort`, `-Dhttps.proxyHost`, `-Dhttps.proxyPort` and
  `-Dhttp.nonProxyHosts`), so a JVM that Maven or Gradle forks uses the proxy. For the old behaviour: name a proxy
  property in `JAVA_TOOL_OPTIONS`, `JDK_JAVA_OPTIONS` or `_JAVA_OPTIONS`, and Wardyn adds none.
  `WARDYN_SANDBOX_JAVA_TRUST=false` drops the proxy properties with the trust store.
- **Recorded Kubernetes runs keep their command output as `stdout`**. A recorded task run on a Kubernetes runner
  now streams on `GET /runs/{id}/output/stream` while it runs. `GET /runs/{id}/output` serves it as `source` `stdout`,
  `complete` once the capture is final, where it read `source` `recording`, always incomplete, after the run ended.
  The run's owner, its sponsor and an admin read it, as they read a Docker run's output; the replay keeps its own rule.
  The output also sits unmasked in the agent container's log on its node until the pod is deleted, as an unrecorded
  run's does. Anyone with `pods/log` on the namespace can read it, not only `pods/exec`, and a cluster log collector
  may ship it off the node and keep it after the pod is deleted. Before this change a recorded run's terminal output
  was in neither place.
  Reaches: Kubernetes deployments with session recording on, and self-hosted Kubernetes runners once they run this
  release. An agent image older than this release keeps no output
  on such a run: it reads empty and `incomplete`, and its recording still replays. Two kinds of image keep an older
  `wardyn-rec`: one pinned in `WARDYN_AGENT_IMAGES`, and a registered pre-wrapped image built `FROM` an older
  agent-base, which carries its own `wardyn-rec` until it is rebuilt. A run started before the upgrade whose recording
  recovery is still pending gets an output gap after it, because the server reads the runner's current capability.
  Use agent images from this release; no setting restores the old source.

### Added

- A run can take a person's or team's agent config from a drive it attaches.
  - Set `agent_config: true` on the drive, directly or in a preset or template. Its Claude Code skills, commands, agents and `CLAUDE.md`, and Codex's `AGENTS.md` and skills, are installed when the run starts.
  - What the image and the repository provide wins, and nothing is written to the drive. The preview's attachments show which drives load.
  - `storage.user_drive.no_agent_config` turns it off.
  - `run.agent_config.load` records, once per run, what the run asked for and what the sandbox reported it installed from each drive. `GET /runs/{id}` shows the same per drive in `agent_config_load`.
  - On Kubernetes the report is read only while the agent container runs, so a run that ends before a read is `not_reported` with reason `unreachable`.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0464_run_agent_config_status` grants `SELECT, INSERT, UPDATE, DELETE` on `run_agent_config_status` to every role granted `UPDATE` on `agent_runs`, other than its owner; without it every run that asks for agent config fails at dispatch ("the run's agent config request could not be stored"), and the run watcher's agent config pass fails on every tick.
- A runner's proxy image can come from a mirror and still take traced runs and run inputs, when it is named by the runner's release digest (`--proxy-image registry.example/wardyn-proxy@sha256:<digest>`). Each released standalone `wardyn-runnerd` and the macOS package carry that digest list, and the engine checks a pulled image against it. See [A proxy image mirror](docs/runner-registration.md#a-proxy-image-mirror).
- A mirror named by tag alone, the Kubernetes runner image and the organisation's own proxy image still need `ghcr.io/cjohnstoniv/wardyn-proxy` by tag. A runner that cannot prove its image logs the digest reference to pin at startup.
- A control-plane outage page says what keeps running while Wardyn's database or servers are down and for how long, what waits, what not to do, how to cut a person's access, what to do after restoring the database, and when an outage can still remove a sandbox.

### Fixed

- A run that ended before its first complete usage reading no longer shows a measured peak memory of 0. Its `usage` reads `memory_unmeasured: true` with no `peak_memory_bytes`, and `wardyn_run_memory_working_set_peak_bytes` leaves it out.
- A model call to a provider's `alias_hosts` name is attributed to that provider in a run's and a unit's model usage, as a call to its `base_url` host is. It was named by the alias host. A run's model usage also names the lines of a provider that another harness of the run was granted.
- A current runner whose proxy image Wardyn cannot prove is refused `run_inputs`, or a traced run's revive or move, with a hint that names the proxy image. It used to say that the runner's wardyn-runnerd was too old.
- `GET /runs/{id}/output/stream` follows a recorded task run on a Kubernetes runner. It answered `409 run_output_not_captured` while the run ran and after it ended.
- A Bedrock model call that AWS answers with a 5xx now leaves a run hint that says Amazon Bedrock failed the call, not that it refused it. A 4xx still reads as a refusal.
- A traced run's root span now links to the caller's span when the run's `correlation_id` is a W3C `traceparent`. Its `run.trace.start` row is now written at dispatch, once the run's masking is complete, so the root span starts there. A run that ends before then gets its root span when it ends, with no link to the caller's span.
- A JVM in a sandbox now uses the run's proxy even when Maven or Gradle forks it, such as a Surefire test fork. With the Java trust store, `JAVA_TOOL_OPTIONS` also gets the proxy properties `MAVEN_OPTS` and `GRADLE_OPTS` carry, unless your Java options already name one.

## [0.11.0-rc.11] — 2026-12-02

### Defaults changed by this upgrade

- **Relayed UI requests carry `X-Forwarded-Prefix`**. Every request the UI-sandbox gateway relays to an app
  carries the path the browser used up to the app's root (`/r/<run-id>/<app>`, behind `WARDYN_BASE_PATH` in path mode).
  It reaches every deployment with the UI gateway on. An app that trusts its proxy's prefix header and was also
  started with that path as its base path now gets the prefix twice. No setting removes the header; an app that
  ignores it is unchanged, and an app that reads it should keep one source of its base path.
- Model calls Wardyn cannot parse are now recorded: a call on the brokered route or through an Azure Foundry gate to a path no parser reads is shown as not counted (`unknown_shape`) with its route template, so `uncounted_calls` can rise where it read 0, each such call stores one more usage row, and on a runner whose audit spool is full such a call can be refused. Reaches every deployment with model usage on (the default). No setting restores only the old coverage; `WARDYN_MODEL_USAGE=off` stops these rows and every token count.
- **Runs record their CPU time and peak memory**. Read from outside the sandbox every 30 seconds and once at
  teardown. For no readings, set `WARDYN_RUN_USAGE=off`; the label on the start histogram stays.
- **A model provider's `extra_headers` go only to its gateway's own endpoint**. They are sent only on a call
  to its gateway's configured host, port and scheme, or an alias host of it. A direct call to another port or scheme of
  the gateway host no longer receives them; the `/wardyn/llm/` route is unchanged. Reaches: deployments with a model
  provider that sets `extra_headers`. For the old behaviour: call the gateway on its configured `base_url` port and scheme.
- **Java sandboxes trust the run's CA**. Where a sandbox's image has a `keytool`, `JAVA_TOOL_OPTIONS` gains
  `-Djavax.net.ssl.trustStore=/tmp/wardyn-java/truststore.p12` (the JDK's default trust plus the run's CAs), and a JVM
  prints `Picked up JAVA_TOOL_OPTIONS` on stderr. For none of it, set `WARDYN_SANDBOX_JAVA_TRUST=false`; for one image
  or command, name your own trust store on the `java` command line, or as `-Djavax.net.ssl.trustStore` in
  `JAVA_TOOL_OPTIONS`, `JDK_JAVA_OPTIONS` or `_JAVA_OPTIONS`.
- **The `otlp` sink marks its spans as sampled.** With `"traces": true`, the spans it builds from audit rows, and the log
  records carrying their ids, carry W3C trace flag `01`. Where a Collector's `tail_sampling` has an unconditional
  `trace_flags` policy, it now keeps every trace containing a Wardyn span, including a caller-correlated trace whose
  incoming `traceparent` was not sampled; before, no Wardyn span carried the flag. For the old result, replace or scope
  the unconditional `trace_flags` policy, and sample Wardyn's traces with a `string_attribute` policy on the sink's
  `service_name` inside an `and` policy with a `probabilistic` one.

### Added

- A JVM in a sandbox trusts the run's CA: the sandbox builds a password-less PKCS12 trust store from the image's own `keytool` (the JDK's default trust plus every certificate in `mitm-ca.pem`) and adds it to `JAVA_TOOL_OPTIONS` for `agent-run`, `wardyn exec`, SSH commands and attach shells, on Docker, Kubernetes and the Linux and macOS VM guests. `WARDYN_SANDBOX_JAVA_TRUST=false` turns it off. It needs JDK 8u342 or 11.0.12 or later; an older JDK gets no store. A library that resets `SSL_CERT_FILE` or `REQUESTS_CA_BUNDLE` itself trusts only the bundle it sets; point it at `/tmp/wardyn/ca-bundle.pem` ([ENV.md](docs/ENV.md#wardyn_trusted_ca_file)).
- UI apps: every relayed request carries `X-Forwarded-Prefix`, the path the browser used up to the app's root (`/r/<run-id>/<app>`, behind `WARDYN_BASE_PATH` in path mode). The gateway sets it in path mode and in host mode and removes any value the browser or a front proxy sent. An app that writes root-absolute URLs can build them under it; host mode alone does not make such an app work ([UI-SANDBOXES.md](docs/UI-SANDBOXES.md#apps-that-write-root-absolute-urls)).
- `features.guest_kernel_sensor`, off by default: a Linux VM on a Docker runner can run a kernel sensor inside its guest. The guest's process starts, connections and sensitive-path writes become `kernel.guest_*` audit rows on the run, sent through the run's proxy. The guest image must carry the sensor, and the reference image's Dockerfile adds it ([Kernel sensor in a VM guest](docs/operations/vm-guest-sensor.md)).
- [What a kernel sensor can see](docs/CONFINEMENT.md#what-a-kernel-sensor-can-see): for each barrier and VM kind, what a host eBPF agent sees, whether the sandbox has a sensor of its own, and which `kernel.sensor.bypass` row the run records.
- **Export redaction per audit sink.** Each `syslog`, `webhook` (best-effort and acknowledged), `file` and `otlp` block takes `redact` with `drop` and `hash` lists of field classes (`path`, `requester`, `tool_arguments`, `hostname`, `client_address`) or fields.
  - `hash` is HMAC-SHA256 under a new top-level `redact_key`.
  - The database copy and the hash chain are unchanged, and JSON sink rows say which fields changed.
  - `wardyn_audit_sink_redaction_config` shows each replica's rules, and `audit.sink_redaction.set` records them at each replica start.
- Inputs to a run by reference. A caller uploads bytes once (`POST /api/v1/run-inputs`, at most 8 MiB), names the id in `POST /api/v1/runs` `inputs`, and the server stages each as a `0400` file in a memory volume in the sandbox, `$WARDYN_INPUTS_DIR/<id>`, before the task starts. The task's 32,000-character cap is unchanged. It is off by default: an admin turns it on with `features.run_inputs.enabled` in the site config. It works on Docker and Kubernetes sandboxes, on this server and on a registered runner that advertises `stage_inputs` (a pool places the run on such a member; any other or unknown substrate is refused with `run_inputs_substrate_unsupported` or `placement_capability`). The files sit in a memory volume mounted at `/run/wardyn-inputs`, and a run with inputs cannot be moved (`409` `run_move_inputs`). A runner offers inputs only on this release's own proxy image. The SDK has `UploadRunInput` and `CreateRunRequest.Inputs`, and the CLI `wardyn run --input`. See [run inputs](docs/operations/run-inputs.md).
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0460_run_inputs` grants `SELECT, INSERT, UPDATE, DELETE` on `run_inputs` to every role granted `UPDATE` on `agent_runs`, other than its owner; without it an upload and a run with inputs fail.
- A model provider with a `base_url` can list `inference_paths`, its gateway's own model routes and the usage dialect each answers in (`anthropic_messages`, `openai_chat`, `openai_responses`, `ollama`), so the run's meter counts calls to them. A remote runner needs the `inference_paths` proxy setting.
- A `custom_endpoint` provider that lists `models` can map its gateway's deployment ids to listed models (`deployments`) and declare the gateway's own deployment operations (`deployment_routes`), so an app that calls a deployment by id passes the model check. Nothing is exempt: an unmapped deployment or an undeclared operation is refused, and the run's `allowed_models` holds the deployment's model too. A remote runner needs the `provider_deployments` proxy setting.
- **What a sandbox costs.** A run's API object carries `usage` (`cpu_seconds`, `peak_memory_bytes`, `source`,
  `sampled_at`, `final`, and `partial` when instances over the per-run cap were left out), read from outside the
  sandbox: Docker's cgroup counters, the Kubernetes metrics API, or a remote runner's own report.
  - `/metrics` adds `wardyn_run_cpu_usage_seconds` and `wardyn_run_memory_working_set_peak_bytes` by
    `confinement_class` and `source`, `wardyn_run_usage_unmeasured_total` and `wardyn_run_usage_partial_total` by
    `confinement_class`, and `wardyn_run_usage_tick_seconds`. They are cumulative since the upgrade and read from the
    database, so aggregate across replicas with `max()`.
  - Run containers and pods carry `wardyn.confinement-class` beside `wardyn.run-id`, so your own cAdvisor and
    kube-state-metrics series join to a class.
  - A macOS VM run's `source: "reserved"` is what the VM held, not measured use. Until its runner reports one, such a
    run has no reading and counts as unmeasured.
  - `WARDYN_RUN_USAGE=off` takes no readings.
- `GET /api/v1/runs/{id}/output/stream` streams a run's stdout as it is written: one `output` event per line, resumable on any replica with `Last-Event-ID` or `?cursor=`, and ending with an `end` event once the run's capture is final. Whoever may read `GET /runs/{id}/output` may follow it, and the stream stops the moment that stops being true. The SDK has `RunOutputStream`, the CLI has `wardyn run output --follow`, and [streaming output](docs/operations/streaming-output.md) describes the wire format.
- **Run tracing.** With `features.run_tracing` on, each new run gets its own W3C trace, and its root span links to the
  caller's when `correlation_id` is a `traceparent`. The run proxy sends a valid `traceparent` from the sandbox on
  unchanged, and adds one naming its own span, a child of the run's, where there is none. Each sent request is
  recorded as an `egress.call.end` row with its start, end, status and outcome, and rows written after the send carry
  `span_id`. The `otlp` sink exports each call as a span with the OpenTelemetry GenAI attributes on model and MCP
  tool calls. The sandbox gets `TRACEPARENT` and `OTEL_RESOURCE_ATTRIBUTES`; with `"sandbox_traces": true` on the
  sink it also gets OTLP exporter variables, and its own spans reach your collector through the run's proxy, checked
  and marked as the sandbox's. Runs on runners get call spans when the runner and the organisation both support them;
  the runner says so when it connects. Off by default.
- The `otlp` audit sink takes `service_name` (default `wardynd`) and `resource_attributes` (string to string, for example `deployment.environment.name`). Both set the resource on every log and span it sends, so a shared collector can route and sample each deployment apart. `service.name`, `service.instance.id` and `wardyn.*` keys are refused in `resource_attributes`. A replica that sets either records `audit.sink_resource.set` at start. See [ENV.md](docs/ENV.md#opentelemetry-logs-otlp).
- A security admin can give a service identity one registry prefix for prewrapped images with `wardyn service-identity update <name> --prewrapped-prefix 'registry.example.com/team/*'` (`PATCH /service-identities/{name}`, `prewrapped_prefix`).
  - It names a repository namespace, never a whole registry.
  - It belongs to the sponsorship it was set under: a new sponsor starts with none, whichever server version made the change, unless the same change names a prefix, which then belongs to the new sponsorship.
  - Setting or changing it is held for a second person when `WARDYN_GOVERNANCE_SECOND_HUMAN` is on; removing it on its own applies at once.
  - `GET /service-identities/{name}` shows it, and `base_images` rows now record which service identity registered them (`registered_by`).
- The identity's token then reaches `POST /base-images` for a prewrapped image whose full reference is under the prefix, and nothing else there.
  - It gets back the row's id, the image, whether it created the row, and the check's status.
  - Each new image starts the same cluster check, and runs only once the check passes.
- At most 4 of an identity's checks may be running at once. A check counts until a server has seen its pods gone from the cluster.
  - Each registration that creates a row writes its `base_image.write` row, with `prefix` and `token_id`, in the same transaction.
  - Each refusal is an `authz.denied` row (`service_image_prefix`, `service_image_checks_busy`) that names the rule, never the image.
- Removing the prefix, a new sponsor, a suspension, a retirement, or a full revoke of the sponsor stops the identity's running checks.
  - A responsive server asks the cluster to delete the check's pods within about 20 seconds, and does the same when it cannot read the identity or the sponsor's session state.
  - The pods then stop asynchronously.
  - A stopped check publishes no verdict, except when a full revoke of the sponsor lands in the instant between the last session read and the verdict's commit.
  - A check's place, and its deny-all network policy, are released only two minutes after it could last have created a pod, once its pods are seen gone in its recorded namespace.
  - If the server running a check stops, another server retries the cleanup until it is confirmed. There is no fixed upper bound, and the place frees no sooner than 15 minutes after registration.
  - The two-minute wait is sized from the Kubernetes API server's default 60-second request timeout, but it is not a guarantee: even with default settings, a create the API server timed out can still land a check pod after its policy is gone, and that pod can run with no network policy for up to 600 seconds.
  - With no server running, a check pod already created can still run up to 600 seconds behind its policy.
  - `GET /me` shows the prefix.
- A `custom_endpoint` provider can list other host names of its gateway (`alias_hosts`). Each gets the same person's or
  service grant's credential as `base_url`'s host, only over TLS on `base_url`'s port and paths, and is inspected,
  model-checked, metered and header-stripped the same way. A remote runner needs the `injection_alias_hosts` and `alias_origins` proxy settings.
- **Runner spool records have a version.** Each connect, the organisation says which record version it stores and
  the runner says which it writes. A runner sends a run's audit records only up to the version the organisation
  stores. It holds the rest of that run's backlog, and the run's exit, until the organisation is upgraded, and stays
  ready meanwhile. The organisation treats a record newer than it stores as a retryable error, never as a refusal, so
  nothing is dropped. A runner from an earlier release cannot read the newer records: drain a runner before you
  downgrade it. See [Runner offline enforcement](docs/runner-offline.md).
- **Call spans on runs placed on runners.** A traced run on a runner gets the same call spans, call rows and
  `span_id` as a run on the server, marked `evidence_source` `runner_asserted`, once the organisation, the runner
  and its proxy image are all this release. The organisation asks for them only from a runner whose caps say it
  keeps them, and the proxy starts them only while the runner's accept says it keeps them and its organisation
  stores them. Admission reserves room for the call record of each request that can be sent upstream, and refuses
  such a request with `414` `audit_record_too_large` before it is sent when its method is longer than 64 bytes or its
  host longer than 253. A runner that cannot take them runs the call unchanged, with no call span. When the
  organisation's support changes, the runner reconnects its live runs' proxies, so their new calls follow it either way. See
  [Call spans](docs/operations/monitoring.md#call-spans).

### Changed

- The `otlp` sink marks the spans it builds from audit rows, and the log records that carry their ids, as sampled (W3C trace flag `01`). This records that Wardyn kept them; it is not a retention promise. Where a Collector's `tail_sampling` has an unconditional `trace_flags` policy, that policy now keeps every trace containing a Wardyn span. That includes a run with no `traceparent` correlation id, which it dropped before, and a caller-correlated trace whose incoming `traceparent` was `00`. Relayed app spans keep their own flags. [Monitoring](docs/operations/monitoring.md#resource-trace-ids-and-samplers) says what each sampler sees.
- `wardyn_run_start_phase_seconds` gains a `confinement_class` label (`CC1`, `CC2`, `CC3` or `unknown`).
- Every Linux, macOS and Windows VM run now records one `kernel.sensor.bypass` row at dispatch, with reason `linux-vm-host-ebpf-blind`, `macos-vm-host-ebpf-blind` or `windows-vm-host-ebpf-blind` and a new `guest_sensor` field (`requested` or `off`). Before, a VM run got the row only for the class it asked for, with a reason naming Kata or gVisor. `kernel_sensor_blind` on `workspace.record` is now true for every VM run.
- Kernel audit rows carry `pid`, `exec_id` and `parent_exec_id` when the sensor's export reports them.
- `wardyn run forward` reconnects on the gateway path, except on Windows. ssh reports when it has signed in and bound every local port, through a `wardyn run forward-ready` LocalCommand. Once that report has come and ssh has kept running 10 seconds, the forward is up. When it ends, the command starts ssh again after 1 second, backing off to 15, and each restart must report within 30 seconds. It stops with an error when the run ends, when the server refuses, or after 2 minutes with no forward up. Each attempt on the ticket path takes a new ticket. Whatever the ssh config says, a reconnecting ssh keeps its `-L` listeners, fails on one it cannot bind, uses no control master, and stays in the foreground (`ForkAfterAuthentication=no`, unless ssh refuses the setting). ssh now runs with `ServerAliveInterval=15` and `ServerAliveCountMax=4`. Ctrl-C exits 0, as the organisation path already did. `--reconnect=false` runs ssh once, as before.
- A refusal on a configured model gateway now says `the configured model gateway` where it named the vendor the gateway fronts. In a run whose providers map deployments it names the provider (`model provider "<name>"`) and carries the name in a new `X-Wardyn-Provider` header. The address stays hidden; `X-Wardyn-Host` is unchanged.
- A provider's `extra_headers` are sent only on a call to its gateway's own host (or an alias host), port and scheme.
  Before, a direct call to another port of the gateway host received them too. The brokered route is unchanged. A policy
  `api_key` grant that sets `alias_hosts` is refused: only a model provider's grant carries it.
- The agent-sandbox backend (`k8s.agentSandbox.enabled`, `WARDYN_K8S_AGENT_SANDBOX`) is no longer experimental. It is
  supported with agent-sandbox `v1.0.9` only; tested at CC1 and CC2 in CI, and qualified at CC3 under Kata 3.32
  (`kata-qemu`) by the hand-run sandbox qualification. Keep and the platform template stay experimental.

### Fixed

- The macOS and Linux guest agents no longer follow a symlinked directory when they write the run's CA files or a managed file. They open each parent directory without following links and refuse the write, creating and removing nothing, when one is a link or not a directory; the Linux agent also verifies that the CA directory is root's before it makes it world-writable and sticky.
- A Linux VM's guest sensor no longer reports `not_delivered` when its kernel probe is seen late in the start window. The probe still has 20 s from the sensor's start to appear in Tetragon's export; once it has, delivery gets its own 12 s window (the ingest's 2 s flush plus one post within its 10 s timeout) from that moment. A probe that is never seen is still `probe_not_seen` at 20 s.
- Azure DevOps: the identity picker's search (`POST /<org>/_apis/IdentityPicker/Identities`), which clients send to find a person by name, is classified as an `identity_read` read instead of being refused as an unrecognized write. A run needs `identity_read` for it; every other identity-picker request is handled as before.
- UI apps: the relay now compares inbound header names ignoring punctuation and case, so `X_Forwarded_For`, `X.Wardyn.Caller` and the like are removed the same as their hyphen spelling.
- A model call on the brokered route to a path Wardyn does not parse, such as a gateway's own inference route, is now recorded as an uncounted call (reason `unknown_shape`) with its route template instead of not at all.
- A client following `GET /runs/{id}/events` could wait for ever on a link that stopped delivering. The SDK now reconnects a stream with no event or keepalive for 45 s, and the server opens the stream at once and tells proxies not to buffer it.
- Egress: the proxy now also removes a sandbox's credential header or gateway routing header whose name differs from the listed one only in punctuation or case (`X_Api_Key`, `x.portkey.config`), the same as its hyphen spelling. Names are compared ignoring punctuation and case.
- Egress: the proxy's own gateway identity and call-id headers, the sandbox's request-id headers, the method and path override headers (including an operation's own override header in a work-item batch), the headers an AWS re-signing sets, the Kubernetes impersonation headers and a gateway's configured extra headers are likewise matched ignoring punctuation and case, so a sandbox spelling such as `X.Http.Method.Override` or `Impersonate_User` is treated as its hyphen spelling. A request to Azure DevOps that carries a punctuated spelling of its method override header (`X_HTTP_Method_Override`) is refused, since whether the server reads it is not knowable. A save of the site configuration or of the model providers that leaves a provider's extra headers as stored is not refused for a spelling the earlier rule accepted. A provider's extra header whose name is reserved or reads as a credential once punctuation is ignored (`Content_Type`, `Pass_Word`) is now refused when it is saved, as are two extra headers that differ only in punctuation or case. A stored configuration is never refused for this: at startup the proxy skips every stored extra whose name a save would now refuse (an extra that matches the gateway's own credential header is left out on each request instead), with one warning naming the header and the reason (never the value), keeps the first of two that differ only in punctuation or case, and leaves the real header alone.
- A Linux VM snapshot no longer leaves the guest's filesystems frozen when the runner stops between the freeze and the thaw: the restarted runner thaws that same VM if it still runs, with VM sandboxes on or off, and keeps trying until the guest reads thawed or the VM is gone. A thaw whose answer is lost or late is checked the same way, and a teardown that cannot remove the VM keeps what that thaw needs. A pending thaw the runner cannot read at start is read again until it can be, and snapshots wait while the runner cannot list them, and on a VM until its own pending thaw is settled. The runner's start-up cleanup no longer cancels or deletes a snapshot that the new runner process starts while that cleanup runs.
- Saving an organisation's MCP server that starts from a command no longer rewrites its sandbox policy when the policy was not edited. A save of another field, such as the description, sends the stored policy back exactly, and an edit of the policy changes only the fields edited, so denied domains, host rules, the confinement class, a narrower host set and a method the editor does not show (such as HEAD) stay as they were. Under Its own policy, removing a declared host never grants another declared host the policy left out.
- The sandbox policy of an MCP server that starts from a command now needs at least one method under Narrower than the run and Its own policy. With every method cleared, the Add an MCP server dialog and the organisation's component editor say "Pick at least one method." and do not save, because no methods would have been stored as every method (or, under Narrower, the run's). A Narrower policy stored with an empty method list, which the server refuses, opens the same way until a method is picked.
- A template saved from the AI composer can be saved again in the same session. The next save names the revision the first one made, so it no longer conflicts with the session's own save, and a new template's next save updates the template the first save made instead of making another. A save by someone else in between still conflicts. The first save of a new template ties the session to the template it made, so the second save's audit row still names the session it was drafted in; Try again after that save opens the next session on that template, and Try again pressed while the save is still being sent waits for it first. On a phone, hiding and showing the draft while that save is being sent keeps Save off until it is answered, and the next save updates the template it made.
- A run's proxy whose run token recovery answer was lost on the way back no longer asks forever with a token the
  recovery already retired. The proxy now sends a recovery key it keeps in memory only, and the server stores the
  answer sealed under that key. The same proxy asking again with the same expired token and key gets the same token
  back while it is still the run's current token, the identity provider still accepts it (its own expiry and
  revocation), and, for a service identity's run, the service is not retired and still has the sponsor that token
  names. Nothing is minted or stamped again, and the ask is
  audited as `run.token.replay` beside the one `run.token.recover` row. Anyone holding only the expired token
  is still refused `token_lineage_retired`, and so is a proxy from before this release, which sends no key. Migration
  `0462_agent_runs_token_recovery_seal` adds the column that holds the sealed answer. The proxy's renew and recover
  requests no longer follow an HTTP redirect, so the key never reaches another origin.
- The broker's log lines for a GitHub token it could not hand back, by the hand-back worker or after a failed mint,
  no longer carry GitHub's error text or a body a proxy on the way answered with. They name the failure by a fixed
  class (`github_status`, `github_rate_limited`, `github_secondary_rate_limited`, `redirect_refused`, `timeout`,
  `canceled`, `transport` or `other`) and GitHub's HTTP status.
- `wardyn-runnerd contain`: a latch whose first save failed still makes the runner's next session fresh once a later save succeeds, so the organisation learns of it from that session's STATE page. Serve records the runs a request targets in `<id>.applied` before it latches any of them, and keeps the record until the request is gone and its receipt is written, so a failed write or a serve restart anywhere in between latches and answers for the same runs. See [Break-glass](docs/runner-offline.md#break-glass-contain-a-run-on-its-runner-host).
- The control-plane heartbeat no longer waits for its outage-window upkeep. The heal and prune run beside it, one pass at a time within 30 seconds, so a slow pass on a healthy replica is no longer recorded as a `cp_outage` window; a real gap between beats still is.
- Moving a run, which no release switches on yet: the commit records the source's cleanup and writes the move's `run.move` success row on its own transaction, so a server lost right after it no longer leaves the move sweep unaware of the cleanup it owes, or the move unaudited. The row's `prior_deliveries` are the grants' deliveries before the move. A move whose row cannot be prepared, or whose grants cannot be read, fails `move_audit_unavailable` without committing. The run history retention sweep keeps a moved run while the move sweep still owes it work. The control plane scans each carried file whole before it passes any of the file's bytes to the destination, holding a file in memory up to 4 MiB and beyond that in a temporary file sealed with AES-256-GCM under a key kept only in memory, with at most 20 GiB spooled at once, encryption included; a file over that alone fails `move_carried_too_large` and one that waits on other spools fails `move_busy`, so a refused file sends the destination nothing and no carried plaintext is written to disk.
- Person erasure blanks the creator on the tombstone of every run whose recordings it erased, a run the retention sweep deleted while the erasure ran included, and `tombstoned_runs` counts the tombstones it blanked. The erasure marks those runs' recordings erased first, and the sweep writes a marked run's tombstone with no creator.
- Switching `WARDYN_SCHEDULED_RUNS` off no longer strands a schedule's booking cancel that had failed: the sweep still retries it, settles the slot and writes its `run.schedule.fire` row once the store answers.
- `GET /run-schedules` pages by `?limit=` and `?offset=`, soonest first, and sets `X-Wardyn-Truncated` while more remain, so an admin's `?view=admin` list is no longer cut at 500 schedules across owners. `?order=id` with `?cursor=` reads every schedule once even while the sweep moves their start times, and the Schedules page reads every page that way.
- A repeating schedule made from an assistant draft is marked drafted with AI on its `run.schedule.create` audit row, as a run made from one is. The runs it books carry no mark.
- A run launched from an assistant draft that waits in a queue, for a one-time start or a full pool, is marked drafted with AI on its `run.create` audit row, as an admitted run is. A run the sweep books for a schedule is not.
- `wardyn governance changes show` names who can approve a pending change that one person decides.
- The service identity token panel in Settings reads every page of tokens, so an older active token behind newer history can be seen and revoked.
- A remote runner's create, move import, proxy revive, and proxy stop or end at a policy generation are now judged on the capabilities of the runner session they are sent on, including whether the policy generation is sent. A reconnect, or another replica taking over the runner's session, could replace that session between the check and the send. The call still went to the replacement: an older `wardyn-runnerd` decodes a spec without a proxy setting the run relies on, and a newer one was sent a revive without the generation its predecessor could not read. Such a call is now refused as the runner being offline (an offline stop or end is still queued), and its retry is judged on the new session's own capabilities. Capabilities not yet known for that session are refused as offline too, never as the runner being too old.
- Walls: when a refresh of the topology fails after an earlier read, the page keeps the last numbers and marks them stale until a refresh succeeds, instead of showing them as the latest 15 minutes.
- Console: the Walls run and organisation live views, and the composer's live stream, now work on a console signed in with a bearer token.
- **Granting `pods: patch` no longer needs a wardynd restart.** wardynd used to check once, at boot, whether it could hold an agent pod for `WARDYN_START_AFTER_READBACK=on`, and a Kubernetes runner never checked after boot. Both now check every 30 seconds in the background, so a grant or a revocation takes effect within about 35 seconds, and a runner reports the change to the organisation. A release the API server refuses (a missing grant or an admission policy) makes the next run refuse within 5 seconds instead of failing at its release. On Kubernetes the refusal sentence says no restart is needed, and setup status gains a `k8s_gated_start` warning naming what is missing on this server while the setting is on. A lost permission is logged at Warn.
- SSH gateway: a connection is closed for liveness only after 90 seconds with no progress from its client, or when one keepalive has gone unanswered for 5 minutes. Progress is a keepalive answer, a global request, channel data read from the client, or a channel write that completed. Before, one keepalive answer later than 30 seconds closed it. On a forward sending toward a slow link, through a TLS listener on 443 especially, that answer could wait behind the forward's data until the whole connection was reset. A dead peer is now dropped within 90 to 120 seconds when nothing is being sent to it, not 30 to 60, and within about 5 minutes while output is still queued toward it. wardynd logs each such close. [Long forwards](docs/operations/ssh-443-only.md#long-forwards) says what else on the path to check.
- A run's events stream and the walls streams, admitted by an API token, kept going after that token was revoked, expired or its CLI session ended, until the stream's 5-minute hold. They now end at the next keepalive, for a person's token and a service identity's alike, as the output stream does before each release.
- The SDK could hang on a stream refusal whose body arrived in part and then stalled, and its default client set no deadline for a stream's response headers. A refusal's body now has 10 s to arrive before the SDK returns its status, and the default client waits at most 30 s for headers. A caller's cancellation still returns its own error.
- With `ha.enabled`, the chart's `WARDYN_PEER_URL` no longer depends on a `POD_IP` that an `env` or `extraEnv` entry may list after it. Kubernetes expands `$(VAR)` only from an earlier entry, so such an install sent every replica a literal `$(POD_IP)` address and other replicas could not reach the holder of a runner's session. The URL now uses `WARDYN_POD_IP_PEER`, a downward-API variable the chart declares just before it; a `POD_IP` you set is kept and no longer feeds the URL, and an explicit `WARDYN_PEER_URL` still wins. Upgrade note: the chart no longer renders `POD_IP` itself, and `WARDYN_POD_IP_PEER` is the chart's own name: an `env` or `extraEnv` entry of it, with the chart generating the URL, fails the render; set `WARDYN_PEER_URL` instead.
- The runner chart (`wardyn-runnerd`) no longer turns drives on when `drives.enabled` is the quoted string `"false"` (for example `--set-string`): both `WARDYN_RUNNERD_DRIVES=1` and the `persistentvolumeclaims` get rule in each runs-namespace Role were switched on by any non-empty string. One check now decides both, and it renders a release whose values have no `drives` block, as 0.10.6 values do under `helm upgrade --reuse-values`, with drives off instead of failing with a nil pointer. Upgrade note: a `drives.enabled` that is not a YAML boolean, quoted `"true"` or `"false"` included, now fails the render with a message naming the value; write it unquoted and use `--set`, not `--set-string`.

### Before you upgrade

- A refusal message on a configured model gateway now reads `the configured model gateway` (or `model provider "<name>"` in a run whose providers map deployments) where it read `api.anthropic.com (via the configured gateway)` or `api.openai.com (via the configured gateway)`: update any script that matches the old text. Upgrade remote wardyn-runnerd before a provider maps deployments; an older runner is refused such a run. Before rolling the server back: an older server ignores `deployments` and `deployment_routes` and goes back to its literal model checks, so a deployment id that is also a listed model would be allowed as that model and not as the model it serves. Drain the runs of every provider that maps deployments, then remove those providers' `deployments` or disable the providers, and only then downgrade. A save from the older console drops both fields.
- A Java process that already sets its own `-Djavax.net.ssl.trustStore` (on its command line or in `JAVA_TOOL_OPTIONS`, `JDK_JAVA_OPTIONS` or `_JAVA_OPTIONS`) keeps it, and Wardyn adds nothing. One that relied on the JDK's default trust alone now also trusts the run's CA, and prints `Picked up JAVA_TOOL_OPTIONS` on stderr; a tool that fails on any stderr output should set `WARDYN_SANDBOX_JAVA_TRUST=false`.
- Double-prefixing depends on how an app combines a configured base path with `X-Forwarded-Prefix`. It reaches only an app that both trusts its proxy's prefix header and was started with `/r/<run-id>/<app>` as its base path. Such an app should keep one source. In path mode the base path the browser uses is `WARDYN_BASE_PATH` followed by `/r/<run-id>/<app>`, so a start-time base must use that published external path. No setting turns the header off.
- Nothing to do when you add no `redact` block.
- To restrict a destination that already receives rows, follow "Rollout, rotation and rollback" in [`docs/ENV.md`](docs/ENV.md#rollout-rotation-and-rollback).
- To roll back to an earlier release, remove the whole sink block of every restricted destination (or pause its ingest) before any older replica starts. Removing only `redact` sends that destination clear rows.
- Run inputs: nothing to do before you upgrade. They stay off until you set `features.run_inputs.enabled`.
- Before you downgrade to a release without run inputs, which would start a run without its inputs:
  1. Turn `features.run_inputs` off: `PUT /api/v1/site-config` with `{"features":{"run_inputs":{"enabled":false}}}`. New creates and preflights with inputs then answer `422` `run_inputs_off` on every replica.
  2. List the runs not yet given their inputs, in every state that has not ended, queued or not:
     ```sql
     SELECT id, state FROM agent_runs
      WHERE input_count > 0 AND inputs_staged_at IS NULL
        AND state IN ('QUEUED','PENDING','STARTING','RUNNING','WAITING_FOR_CONFIRMATION');
     ```
     Let each start, which stamps it, or kill it (`wardyn run kill <id>`). Repeat until the query returns no row.
  3. Stop every replica: the upgrade strategy is `Recreate`. Run the query once more while none runs, which catches a create that was in flight when the switch went off.
  4. Only when it returns no row, start the older release. When it lists a row, start this release again, kill that run, and go back to step 3.
  A run that is staged or has ended is safe on the older release, because no release starts a task twice.
- Runs whose apps call model routes Wardyn does not parse now show those calls as not counted (`unknown_shape`), so `uncounted_calls` can rise after the upgrade where it read 0. Migration `0458_run_model_usage_url_template` adds a column; rolling back leaves it in place and an older server ignores it.
- A run whose provider declares `inference_paths` needs a runner that carries the `inference_paths` proxy setting; an older runner is refused that run with `runner_proxy_setting_unsupported`. A runner of this release carries it.
- Migration `0457_agent_runs_usage` adds nine columns to `agent_runs`, validates one check, creates one partial index,
  and creates the small `run_usage_aggregates` table. No row is rewritten. On a large `agent_runs`, build
  `agent_runs_usage_unobserved_idx` `CONCURRENTLY` first.
- Un-aggregated `wardyn_run_start_phase_seconds` queries now return one series per class.
- Upgrade remote runners to read their runs' usage; an older runner's runs have none.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0457_agent_runs_usage` grants `SELECT, INSERT, UPDATE` on `run_usage_aggregates` to every role that was granted UPDATE on the agent_runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the ALTER DEFAULT PRIVILEGES step in Operations, grant it the same as soon as the migration has run. Until then no run's usage is counted in `/metrics`.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0459_run_output_offsets` grants `SELECT, INSERT, UPDATE` on `run_output_captures`. It grants them to every role that was granted UPDATE on the agent_runs table, other than its owner. Without them a run's output keeps no offsets and its stream ends incomplete.
- A rule keyed on `kernel.sensor.bypass` reasons sees three new values, on VM runs that had no row before.
- To use the in-guest sensor, upgrade the runner and its proxy image to this release, rebuild the Linux VM guest image, then set `features.guest_kernel_sensor.enabled` to true in site config. An older runner or proxy image starts the run without the sensor and records why. To stop it, set `features.guest_kernel_sensor.enabled` back to false.
- `features.run_tracing.enabled` needs this release's proxy image (`WARDYN_PROXY_IMAGE`, `k8s.proxyImage`, digest-pinned
  desktop examples). Upgrade it before you turn the switch on: an older proxy refuses a traced run's configuration,
  and the run does not start or revive. Migration `0461` adds `agent_runs.trace_id`.
- With the switch on, every new run is traced. A runner is refused traced runs at create, revive and move
  (`too old for trace`) when it is older than this release, or when its proxy image is not
  `ghcr.io/cjohnstoniv/wardyn-proxy` by tag at its own release or later. That includes a proxy image mirror, a
  digest pin and a custom image. Upgrade such runners or change their image before you turn the switch on.
- To go back: turn the switch off, then let every traced run end (or end it) before you start an older wardynd, and
  do not revive a kept traced run on the older release. An older wardynd stores a live traced run's call records
  without their times.
- Defaults changed: with `"traces": true` on the `otlp` sink, Wardyn's spans and the log records carrying their ids now carry the sampled flag. A collector whose `tail_sampling` has an unconditional `trace_flags` policy keeps every trace containing a Wardyn span, caller-correlated mixed-service traces included. A policy added beside it does not reduce that. To sample Wardyn down, replace or scope the `trace_flags` policy, then sample Wardyn with a `string_attribute` policy on the sink's `service_name` inside an `and` with a `probabilistic` one. Check what the change does to other services' traces. `service_name` and `resource_attributes` change nothing until set.
- Before you set `service_name`, check that no traced run's app uses the same `service.name`: the relay now refuses such an export (`422` `otlp_export_invalid`, naming the rule `reserved_name`). Each replica checks only its own `service_name`, so set the same value on every replica of a deployment, and change it on all of them together.
- Rollback: an older wardynd refuses a sinks config that has `service_name` or `resource_attributes` (unknown key) and does not boot. Remove both from the `otlp` block before you start an older release. Spans then go back to carrying no flag.
- Migration `0463_service_prewrapped_prefix` adds `service_identities.prewrapped_prefix` and `prewrapped_prefix_since`, and `base_images.registered_by`, all empty on existing rows, and the empty table `service_image_check_work`, granted to the app role on split-role installs.
  - No row is rewritten.
- Nothing needs to be sequenced. During a rolling upgrade:
  - an older server answers the identity's `POST /base-images` with `403` `service_scope`;
  - a sponsor change, suspend or retire made on an older server still ends the identity's prefix or makes it unusable.
- To roll back: an older `wardynd` ignores the new columns and the table, and the identity's `POST /base-images` answers `403` `service_scope`.
  - Rows it registered stay ordinary prewrapped rows.
  - A check that was running on an upgraded server that is replaced, with no upgraded server left, stops at its pod's 600-second limit after the pod starts, and the hourly orphan sweep removes it.
  - On the next upgrade, the leftover rows of `service_image_check_work` are reaped and released.
- On the next upgrade, a stored prefix works again only if the identity's sponsor did not change in between. To make sure it does not come back, remove it first with `--prewrapped-prefix ''`.
- A held prefix change cannot be approved on an older `wardynd`: it answers `400`, because the held body has a field it does not know. Reject it, or let it expire.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `service_image_check_work` to every role that holds `UPDATE` on `base_images`, other than that table's owner. A role that is not one of those, nor a member of one, is granted it by hand.
- A script that waits for `wardyn run forward` to exit when its connection drops now waits through reconnects. Pass `--reconnect=false` for the old behaviour.
- Adding, changing or removing a provider's `alias_hosts` removes every person's stored credential for it, as a
  `base_url` change does: people save their key or sign in again. A provider that lists alias names sends its
  credential only over TLS on `base_url`'s port, to `base_url`'s host too. Upgrade remote wardyn-runnerd before a run
  uses alias names. Add alias names only after every server replica is upgraded: a run's credential grant carries
  them, and a server without this change cannot read that grant, so the run's credential and revive fail on it. Before
  rolling back the server, remove every provider's `alias_hosts` and end the runs that used them, for the same reason.
  Rolled back with `alias_hosts` still stored, an older server ignores the site-config field, so the names get no
  credential, and a save from the older console drops it. A provider's `extra_headers` are now sent only on a call to
  its gateway's own host, port and scheme: a tool that called another port of the gateway host directly and relied on
  them must call the configured port.
- Upgrade wardynd before runners. A runner sends newer audit records only to an organisation that stores them, and
  holds them otherwise. To downgrade wardynd: turn `features.run_tracing` off, wait until every run placed on a
  runner while it was on has ended and its runner has reported its exit, then downgrade. If you downgrade sooner,
  those runs' audit and exit wait on their runners, kept, until wardynd is upgraded again.
- To downgrade a runner that served traced runs to an earlier release, drain it first. Turn `features.run_tracing`
  off or stop placing runs there, then wait until every run it served has ended and shows its exit in the
  organisation. A run's exit is sent only after its whole audit backlog, so the runner then holds no record an
  earlier release cannot read. A runner downgraded sooner does not come ready until it is upgraded again. What it
  already stored is kept, and the upgrade replays it. Never downgrade a runner under a live traced run. That run's
  proxy holds its newer records, and every record queued after them, and refuses its requests once its audit room is
  spent. If the run ends before the runner is upgraded again, the records it held are counted as lost.

### Known issues

- Kata (CC3) with the agent-sandbox backend has two limits. A Kata node must set `disable_guest_empty_dir = true`, or
  `disk_mib` is not enforced. An exec that writes to stdin and then closes it loses the output that follows the close
  (Kata 3.32's shim); Wardyn's own execs that send no input start with no stdin and keep all their output.
- A runner's labels do not choose or restrict where a run is placed in this release, and pools have none, so a pool
  cannot be chosen or required by a label.
- With the Kubernetes agent-sandbox runtime (`k8s.agentSandbox.enabled`), the hold that starts a run's extra containers
  only after the proxy has confirmed the run's policy does not apply yet: that backend cannot hold the agent pod, so a
  deployment with `WARDYN_START_AFTER_READBACK=on` refuses a run with extra containers placed there with `422`
  `request_field_unavailable` (field `containers`) instead of starting it held. The agent-sandbox path is planned for
  0.11.1.
- Re-signing AWS requests at the proxy on a person's own runner is on by default (`WARDYN_AWS_SIGV4_AT_PROXY`) and has
  not been verified end to end on a person's runner ([CREDENTIALS.md](docs/CREDENTIALS.md)).
- With more than one replica, each replica masks a list token staged on another at its next mask pass that reads the
  token. A pass that cannot read the token retries at the next pass, which runs every minute. List tokens never enter
  runs or runners. Masking on every replica at once is planned for 0.11.1.

## [0.11.0-rc.10] — 2026-12-01

### Added

- `WARDYN_LLM_BASE_URL`: every run with a model lane gets the brokered model route as a variable, whatever its workload (a harness, a command, a custom image). An app that brings its own model SDK uses the value unchanged as its base URL, with the placeholder key, and the proxy adds the credential there. It holds the base of one model family, the first lane that has a provider: `<proxy>/wardyn/llm/anthropic` on an Anthropic lane, and `<proxy>/wardyn/llm/openai/v1` (or `.../openai` when the gateway supplies its own path prefix) on an OpenAI lane. When no lane has a provider, it holds the first model lane's route, where the proxy answers with its refusal. It is unset on a run with no model lane or with only subscription, Bedrock or Azure lanes. No `ANTHROPIC_BASE_URL` is set for an app. A proxy URL that ends in a slash no longer gives `//wardyn/` routes, `WARDYN_CODEX_BASE_URL` and `OPENAI_BASE_URL` included. See [CREDENTIALS.md](docs/CREDENTIALS.md#bring-your-own-app-not-a-harness).
- A model provider can list the models it serves (`models`, with an optional context window each) on the `anthropic_api_key`, `openai_api_key`, `custom_endpoint` and `local_model` kinds. Each harness's `model` must then be on the list and stays the default. A person picks one model per run from the list in the console or with `model` in `POST /runs`; a model the provider does not list is refused `422` `model_not_listed`, the run's start checks the pick again, and revive and restart keep it. Claude Code's tier models are set to the pick. The run's proxy refuses a model call to that provider, on any lane, naming a model not on the list in its body or path, or naming none it can read, and any request the proxy itself forwards to another port of that host (`brokered:provider-models`); an opaque tunnel there is left to policy. A provider with no list is unchanged. The console's provider editor now shows a `custom_endpoint` provider's Claude Code `fast_model`, to change or clear. Migration `0456_agent_runs_model` adds the run's `model` column. See [Models a provider lists](docs/operations/model-gateways.md#models-a-provider-lists).
- A `custom_endpoint` model provider can list `path_prefixes`, up to 8 more paths on `base_url`'s own host, such as `/deployments` beside `/inference`. A direct call through the run's proxy to one of them gets the same person's token as `base_url`, with no second provider or sign-in. The prefixes share `base_url`'s scheme, host, port and token. They add no host to the allowlist, and the brokered `/wardyn/llm/*` route still goes to `base_url`. Wardyn terminates TLS on that host so a direct HTTPS call can carry the token, only to `base_url`'s port and only for a path with one meaning (no `;` parameter and no escaped `/`, `\`, `;` or `%` on a direct call; a brokered call is judged on the path it sends), and drops the sandbox's own token on every path of that port. A direct call passes the run's ordinary egress checks, so a gateway on a private address needs its own `internal_hosts` entry. A bad list is refused with `model_provider_path_prefix_invalid`, and a change removes every person's stored credential, as a `base_url` change does; a running run's token stops at its next refresh, even after a key is saved again. An `extra_headers` edit on any `custom_endpoint` now does the same, since the run keeps the old headers: relaunch it. A run started before this release, on a provider with no `path_prefixes`, can pick up a key saved again after an `extra_headers` edit and send it with the old headers. Stop such a run before the key is saved again, then relaunch it. Settings › Model providers edits the list ([model gateways](docs/operations/model-gateways.md#more-paths-on-the-same-host)).

### Fixed

- A stale approval whose held request had timed out no longer stays pending until the run ends. When a run's proxy confirms the policy a live egress edit or a revive started, Wardyn closes each pending approval of that run raised under an earlier policy. Each closes as a decision on it would: `CANCELLED`, reason `policy_changed`, one `approval.cancel` row. The console also offers Close on a stale approval, which closes it only while it is still stale and never denies it ([POLICIES.md](docs/POLICIES.md#an-approval-is-bound-to-the-policy-it-was-raised-under)).
- A sign-in provider whose client cannot ask for `openid` can now be set up in the console: the provider form's sign-in service has a "Request an identity token (openid)" switch (`oidc.require_id_token`), on by default, which needs "Match the person to their console sign-in" off when turned off. A sign-in on a provider that asks for an identity token and gets none now fails with `id_token_missing` instead of `identity_binding`, and one whose authority answers `invalid_scope` fails with `scope_refused` instead of `exchange_failed`; the console points the person to the switch for both ([Endpoint sign-in](docs/operations/endpoint-sign-in.md)).
- "Available to → Only these → User" now searches People: the admin picks a person, sees their email and sign-in id, and Add saves the sign-in id, the value a run is matched on. Typed text that is not picked is saved as typed. On a deployment with OIDC sign-in, the availability read warns about a person entry that matches no current People record, such as a name copied off the People page, more than one record, or only a directory address Wardyn cannot confirm a sign-in uses, and its action opens the search. An add from this list never turns a deny into an allow (`keep_deny`, refused with `capability_grant_deny_held`). Existing entries are not rewritten and grant matching is unchanged.
- The console takes react-router 7.18.5 for two high advisories in 7.18.4 (GHSA-2rq8-3rm6-2w8f, GHSA-qhgm-jj2j-75wj), and the `agent-vscode` image replaces the cross-spawn 7.0.6 that code-server bundles with 7.1.0 (CVE-2026-137199).

### Before you upgrade

- A run needs a remote runner whose `wardyn-runnerd` names two proxy settings, each on its own condition, as this release's does. A provider with `models` (other than `local_model`) needs `provider_models`; a `custom_endpoint` provider with `path_prefixes` needs `injection_path_prefixes`. An older runner is refused the run before it starts, with `runner_proxy_setting_unsupported` naming the setting. A provider with neither runs there as before. On the organisation's own infrastructure the run's proxy image must be this release's too: an older proxy refuses a config that names either setting, so such a run fails at proxy start. Set `models` or `path_prefixes` only once every control-plane replica runs this release: a replica of an earlier release dispatches the run without the model list, so its proxy checks no model name, and grants the provider's credential for the whole host, with no path restriction.
- `WARDYN_CLI_SIGN_IN_REQUIRE_CODE` is now on by default. Approving a CLI sign-in now needs the code `wardyn login` prints in the terminal typed on the approve page, which no longer shows it. An approve without the right code answers `400` `cli_sign_in_invalid_request`. Set `WARDYN_CLI_SIGN_IN_REQUIRE_CODE=false` to show the code on the page and approve without typing it.
- `WARDYN_ENV_SECRET_PLACEHOLDERS` and `WARDYN_FILE_SECRET_PLACEHOLDERS` are now on by default. An `env_secret` or `file_secret` grant whose scope names a `host` now gets a placeholder (`wardyn-placeholder:<id>`) in the sandbox's variable or file instead of the value, unless it misses a limit. A grant that misses one gets the value in the sandbox as before, and `run.secret_placeholder.resolve` records why: the host is not an exact `allowed_domains` entry or already carries another credential, the value spans lines, the grant's injection grant could not be recorded, or its injection rule did not decode ([AUDIT-ACTIONS.md](docs/AUDIT-ACTIONS.md) lists the causes). A grant whose scope names no host still puts the value in the sandbox.
  - For a grant that gets a placeholder, the run's proxy replaces the placeholder's exact bytes with the value only where they already appear in the `Authorization` header of a request to that host. It adds the value to no request that does not carry them there: a placeholder inside Basic auth's base64, in another header, in the URL or in the body reaches the host unchanged. A program that uses such a grant's value any other way, such as signing locally, now fails, and a plain-HTTP request to its host is refused.
  - Set `WARDYN_ENV_SECRET_PLACEHOLDERS=false` or `WARDYN_FILE_SECRET_PLACEHOLDERS=false` to put the value in the sandbox again. Neither covers a `runner_resident` grant, which has its own switch, below.
- `WARDYN_RUNNER_SECRET_PLACEHOLDERS` is now on by default, and is separate: turning off the two switches above leaves it on. On a person's own runner, a `runner_resident` `env_secret` or `file_secret` grant whose scope names a `host` now gives the runner a placeholder instead of the value, and the organisation's egress fills it, so requests to that host leave from the organisation's network (`via_org`). The same limits and the same `Authorization`-only fill apply, and a grant that misses a limit is delivered `runner_resident` as before. Set `WARDYN_RUNNER_SECRET_PLACEHOLDERS=false` to deliver the value to the runner again.
- `WARDYN_PROXY_RESPONSE_SCRUB` is now on by default. On each new dispatch, and at an existing run's next revive, the run's proxy replaces a credential it holds with `<secret-hidden>` when an upstream response echoes it, in headers and body, on intercepted and brokered routes. A tool that read the echoed value back now gets `<secret-hidden>`. It matches exact bytes, so a compressed or re-encoded echo still passes, and on a stream an event's last bytes can arrive with the next. It covers a run's proxy, not an MCP server sandbox's proxy. A run already running on a runner that scrubs, or on the organisation's infrastructure, is scrubbed from its next revive, and its scrubbed bodies lose `Content-Length` from then.
  - A scrubbed answer keeps its headers masked. A `1xx` or `204`, `HEAD` included, drops the upstream's `Content-Length`; an answer to `HEAD` and a `304` may keep it as the representation's length; any other answer drops it.
  - A runner older than 0.10 cannot scrub. A new dispatch there of a run that holds a credential the organisation knows of is refused, naming `scrub_responses`, until you upgrade the runner. That is most runs: a model provider credential the proxy adds counts, and so do any credential grant and an organisation upstream proxy. At a revive there, a run is refused the same way when it is already stored with the scrub, or when the switch is on at that revive and the run holds a credential, as one dispatched before the upgrade may. A run without one starts there unscrubbed, but only when the dispatching replica knows that runner's caps; otherwise it gets the scrub and is refused. Such a run's runner's own upstream proxy login is not scrubbed, as before 0.11.0: upgrade the runner. A restart counts as a revive. A live egress edit that falls back to a revive keeps the run's stored setting, so a narrowing is never refused for it. Operator setup names each such runner (`scrub_refused:<runner>`) that is claimed, connected to the replica that answers and listed by the runner store.
  - Set `WARDYN_PROXY_RESPONSE_SCRUB=false` to turn the scrub off for new dispatches; a revive then leaves a run stored without the scrub as it is. A run already stored with the scrub keeps it on revive after the switch is turned off, so a runner that lacks the setting can still refuse it: the switch lifts the revive refusal only for runs stored without the scrub. A model gateway route carrying the identity token is scrubbed either way.
- `WARDYN_GIT_PAT_BROKER_OFF_REFUSED` is now on by default. While `WARDYN_GIT_PAT_BROKER` is `off`, an operator's run whose `git_pat` the broker-off lane would put in the sandbox is now refused with `git_pat_broker_off_resident`, at Review, at dispatch and on revive, as a member's run already was. With the broker on, the default, nothing changes. Set `WARDYN_GIT_PAT_BROKER_OFF_REFUSED=false` to let operators' runs hold the PAT again.
- `WARDYN_AWS_SIGV4_AT_PROXY` is now `on` by default, for new dispatches. It builds on the proxy-side AWS session (`WARDYN_AWS_SSO_PROXY_INJECT`) and does nothing while `WARDYN_AWS_SSO_ENDPOINT_OVERRIDE` is set.
  - A `bedrock_sso` provider's lane, or an AWS CLI component's, is re-signed only when the proxy can sign for every one of its AWS hosts. Its `~/.aws` profile then prints a placeholder key pair, with no SSO token cache and no route to the IAM Identity Center hosts, and the proxy signs each AWS request again with role credentials the sandbox never holds.
  - Any other lane keeps its old path: the proxy adds the AWS session at the `portal.sso` host, and the role credentials the SDK mints stay in the sandbox. Operator setup warns of such a lane (`aws_sigv4_fallback:<provider>`) for a `bedrock_sso` model provider only; an AWS CLI component's lane gets no warning.
  - On a re-signed host the proxy now refuses some requests the sandbox could send before, among them a request not signed with the placeholder key, a presigned URL, a chunk-signed upload (for the AWS CLI set `payload_signing_enabled = false`), an event-stream request body such as Bedrock's bidirectional stream, any STS action but `GetCallerIdentity` and any IAM action but a read. Streamed responses, such as `InvokeModelWithResponseStream`, are still re-signed and relayed. [ENV.md](docs/ENV.md#wardyn_aws_sigv4_at_proxy) lists every refusal.
  - A runner whose `wardyn-runnerd` is older than 0.10 cannot re-sign, so a re-signed lane's runs on it are refused. Upgrade those runners first. Operator setup names such a runner (`aws_sigv4_refused:<runner>`) only when a `bedrock_sso` provider's lane is re-signed and the runner is claimed, connected to the replica that answers and listed by the runner store; it does not name one for an AWS CLI component.
  - Set `WARDYN_AWS_SIGV4_AT_PROXY=off` to keep the role credentials in the sandbox as before. Earlier releases read `on`, `true` and `1` as on and every other value, unset included, as off. This release reads `off`, `false`, `0` and `no` as off and every other value, unset included, as on, and warns at boot of a value other than these, `on`, `true`, `1` and `yes`.

### Known issues

- A runner's labels do not choose or restrict where a run is placed in this release, and pools have none, so a pool cannot be chosen or required by a label.
- With the Kubernetes agent-sandbox runtime (`k8s.agentSandbox.enabled`), the hold that starts a run's extra containers only after the proxy has confirmed the run's policy does not apply yet: that backend cannot hold the agent pod, so a deployment with `WARDYN_START_AFTER_READBACK=on` refuses a run with extra containers placed there with `422` `request_field_unavailable` (field `containers`) instead of starting it held. The agent-sandbox path is planned for 0.11.1.
- Re-signing AWS requests at the proxy on a person's own runner is now on by default (`WARDYN_AWS_SIGV4_AT_PROXY`) and has not been verified end to end on a person's runner ([CREDENTIALS.md](docs/CREDENTIALS.md)).

### Corrections to the 0.11.0-rc.9 notes

- Correction to the 0.11.0-rc.9 notes on list tokens: the 0.11.0-rc.8 Known issue still holds in 0.11.0-rc.9 and in this release. With more than one replica, each replica masks a list token staged on another at its next mask pass that reads the token. A pass that cannot read the token retries at the next pass, which runs every minute. List tokens never enter runs or runners. Masking on every replica at once is planned for 0.11.1.
- Correction to the 0.11.0-rc.9 notes on the Kubernetes agent-sandbox runtime (`k8s.agentSandbox.enabled`): the refusal described there, `422` `request_field_unavailable` (field `containers`) with `WARDYN_START_AFTER_READBACK=on`, applies to a run with extra containers placed there.
- Correction to the 0.11.0-rc.9 notes on approvals pending at the upgrade: an approval raised through an older replica that keeps serving after the migration is unstamped too, and cannot be approved or denied. Stop every older replica before the new one starts.
- Correction to the 0.11.0-rc.9 notes on `approve_each`: a control plane or proxy from before 0.11.0-rc.9 refuses a policy that holds an `approve_each` rule, so upgrade both before you write one.

## [0.11.0-rc.9] — 2026-11-30

### Added

- With `WARDYN_START_AFTER_READBACK=on`, a run with extra containers is held on Kubernetes 1.30 or later: Wardyn creates its pod unscheduled and releases it only after the proxy confirms the run's policy, so the pod's startup, extras included, comes after the readback. If anything else removes that hold, the run is failed and its sandbox stopped; its containers may have started first, and the `run.create` row records `gate` `not_held` with a hint that says so (on a runner the row records `not_released`, and the hint still says so). If the answer to the release is lost or comes too late, the run does not go on and its sandbox is stopped; its containers may have started, after the readback, before the stop. On a registered runner the release is refused before it is made, so nothing is released, while the runner would start nothing on the run: it is contained by the organisation or by a local operator on the runner's host, quarantined, failing or past its lease, the runner is offline or revoked, or the runner's own state is not yet saved. If the runner finds one of these conditions when the release, or the wait for the start, returns, it refuses to confirm success; the release may already have applied and the containers may have started. Either way the run does not go on and Wardyn then tries to stop its sandbox. The run's MCP servers that start in a sandbox of their own start before the readback, as for every run. Where the pod cannot be held (Docker, the agent-sandbox backend, a cluster older than 1.30, a service account without `pods: patch`, a runner older than this release), a new run is refused at create. A queued run is checked again at dispatch, under the setting and capabilities then current, and only one that cannot be held fails there, before any sandbox is created.
- Runners carry labels: proposed by the runner at registration (`wardyn-runnerd register --label key=value`, the runner chart's `labels`), confirmed by a security operator (`wardyn runner label`, `PUT /runners/{id}/labels`, audited as `runner.label.write`). `run.create` and `run.queue.start` record the confirmed ones as `runner_labels`, the run read shows them, and the OTLP export carries them as `wardyn.runner_label.<key>`. A runner's proposed labels are shown, never recorded. Labels choose and restrict no placement in this release.
- An administrator can drain a registered runner before maintenance (`wardyn runner drain <runner> --reason <text>`,
  `PUT /api/v1/runners/{id}/drain`) and undrain it afterwards (`wardyn runner undrain <runner>`, `DELETE` on the same
  path). A drained runner stays in its pools but takes no new run: a new run that could go only there, a run pinned to
  it and a lost run's revive on it are refused with `runner_draining`, and a queued run waits for another runner. Its
  running runs go on, with attach, exec and SSH. The drain waits for any launch that is placing a run on the runner,
  so once it returns, In use counts every run that will start there. The runner lists and a runner's detail show
  the drain (`drain`).
  Migration `0452_runner_drains` adds the `runner_drains` table, one row for each drained runner.
- An administrator can keep a drive on an organisation Kubernetes runner: a pre-provisioned claim in one of
  its runs namespaces, which runs then mount on that runner alone (`PUT /api/v1/drives/{id}/place`). Off by default.
- A policy-bound approval records the assigned run generation or sealed MCP policy; Wardyn checks that stamp at decision. When a revive or an in-place egress edit changed the run's policy after the request was raised, approve and deny answer `409` `approval_policy_changed`, Wardyn closes the approval as `policy_changed` and the agent asks again, with an `approval.cancel` row when the audit write succeeds. A policy-bound raise, rejoin, poll or approval-gated credential mint from a proxy that has not shown it enforces the run's current policy, such as in the seconds after a start, gets `503` `approval_policy_unknown` and raises nothing. `credential_reauth`, `human_takeover` and `file_download` bypass the check. A run proxy whose start Wardyn cannot confirm (a runner or proxy image older than `0.10.0-rc.18`, or a run dispatched before starts were recorded), on a run that has only ever had one policy, is stamped with the one policy Wardyn assigned; Wardyn did not confirm the proxy loaded it. An MCP server's proxy is stamped only with its own sealed policy. Migrations `0454_approval_policy_stamp` and `0455_approval_policy_fence` add the stamp and the database check. See [POLICIES.md](docs/POLICIES.md#an-approval-is-bound-to-the-policy-it-was-raised-under).
- A tool-call approval decided under an earlier policy is not honoured at its deadline by a proxy that fails the policy check. The expire step runs the same check as the poll: that proxy gets `503` `approval_policy_unknown`, a request whose verified subject differs from the approval's gets the approval-not-found `404`, neither is told the approval's state, and the tool gate treats either as not approved.
- A `host_rules` rule can set `effect: approve_each`. The proxy holds a matching request until a person approves that exact request: its origin, method, path, query and body, the Content-Type and Content-Encoding headers, and the proxy that sends it. The console shows sizes and hashes, never the query or body text, so a person approves a request they cannot read: Wardyn guarantees it is this one request, once, not what it says. An approved request is delivered at most once. A request with a query or body over 1 MiB, or with a trailer, is refused without asking. On a request matching `approve_each`, one request on a grant that needs approval can need two approvals, and a declined or unsent request can leave a minted single-use credential unused. Other headers may differ from the ones approved. See [POLICIES.md](docs/POLICIES.md#an-exact-request-hold-effect-approve_each).
- Three kinds of earlier approval end when the policy changes: a `git_pat` run lease, a standing Azure DevOps capability approved for the run, and an unspent Azure DevOps `once`. Wardyn closes each when it next meets it, as `policy_changed` with its `approval.cancel` row in the same transaction, and the next use asks again. A mint that meets an ended lease asks once more: a pending replacement answers `409` with its id, a current approved row can mint at once, and a deny or cancel keeps its refusal. The git helper and the proxy's git route follow the `409` within the deadline they started with. Stale history on one grant is ended 64 approvals at a time; while more remain, the raise answers `503` `approval_policy_unknown` and the next ask continues, and a plain `503` ends that helper run. A live egress edit ends the proxy's standing Azure DevOps capabilities, and an answer or admission the edit made stale is refused with a message to retry; a denial, a timeout or a control-plane refusal keeps its own. Closing a lease does not revoke a `git_pat` value already issued: it stays valid at the forge until the forge's own expiry, revocation or rotation. Other approvals keep their limits, as [POLICIES.md](docs/POLICIES.md#an-approval-is-bound-to-the-policy-it-was-raised-under) lists.

### Changed

- On the server's Kubernetes cluster with the per-run Service on, a run with extra containers now creates its agent pod or Sandbox only once the run's endpoint names its proxy and the proxy is ready, so the extra containers no longer start before their proxy. A run without extra containers still starts its agent pod or Sandbox beside its proxy.
- A list source's file with more entries than the cap (256 for an allowed list, 1024 for a denied one) now fails as `too_many_entries` instead of `parse_invalid` at the line that passes it. A write or approval names the cap and that line in its answer; a refresh records the class and keeps the last good list. Both caps are now in the list-source guide.

### Before you upgrade

- Drives kept on organisation Kubernetes runners are new and off by default. Turn them on with `features.org_runner_drives.enabled` in site config, set `drives.enabled` in the `wardyn-runnerd` chart, and keep each drive on its runner and runs namespace with `PUT /api/v1/drives/{id}/place`. Only an administrator's pre-provisioned claim (`k8s_pvc_static`) can be kept, and a kept drive mounts on that runner alone. A place holds while the switch is off: the drive then mounts nowhere new until you turn the switch on again or remove the place. Any run in a runs namespace can mount any claim there, so keep only drive claims in it and give teams that must not read each other's drives their own runs namespaces. Migration `0453_drive_runner_places` adds the table `drive_runner_places`. Update the runner to a release that supports kept drives (0.11.0-rc.9 or later) and set `drives.enabled` on it first: an older runner is never sent a kept drive. The table is read whatever the switch says: on a split-role install whose app role misses the grant on `drive_runner_places`, every run with a drive, and the drive catalogue, fail from the upgrade on, switch on or off.
- Keep the first drive on a runner only once every control-plane replica runs this release. An older `wardynd` that was already serving when migration `0453_drive_runner_places` ran keeps serving, because the unknown-migration refusal is checked only at boot, and it reads no place: it would mount a kept drive as if it had none. The chart's `Recreate` strategy and Compose stop every older replica before the new one starts; with any other rollout, stop every older replica first. Every `PUT /api/v1/drives/{id}/place` needs `"old_servers_stopped": true`. A place write is refused `409 drive_place_old_server`, and nothing overrides it, while the replica that answers has seen in the last two minutes a `wardynd` before this release, or one whose label cannot be read; stop it. It is refused `409 drive_place_unknown_sessions` while it has seen a session on the server's own database login that names no release: check each listed session, then resend with `"confirm_sessions_digest"` set to the answer's `sessions_digest`, which the audit row records. If the sessions have changed when you resend and some are still unknown, the answer is `409 drive_place_sessions_changed` with a new digest; if none is left, the write goes through. While any drive has a place, each replica records `drive.place.old_client_seen` once each UTC day for each distinct application label it sees. The place fence does not stop an older server's runs: one that serves while a drive has a place can still mount it as if it had none. If the alarm names a server, stop that process at once and check that it has ended: it can still dispatch queued and scheduled runs with no request arriving. Then stop or review the runs it started. Taking it out of its Service cuts its traffic while you stop it, and never replaces stopping it. An older wardynd refuses the migrated database. Never boot one with `WARDYN_ALLOW_UNKNOWN_MIGRATIONS` while any drive has a place: to roll back, remove every place first, because it does not read them.
- Approvals still pending when you upgrade carry no policy stamp, so none of them can be approved or denied afterwards, a `credential_reauth`, `human_takeover` or `file_download` request apart. Decide them first. They still show as pending, with decisions off. This release's server closes one as `policy_changed` when an authorised person tries to decide it, or when a current proxy for the same run or MCP server, acting for the same subject, polls it, rejoins it or retries a credential for it and passes the policy check, and the agent asks again. Otherwise it may expire or be cancelled when the run ends. Nothing sweeps at boot. An older binary's decision on one fails and closes nothing.
- A request that waited for a person is now judged against the run's denies again, so a live egress edit that denies its host stops it. A domain's first-use approval is checked when the approval releases it. A host call is checked when its approval releases it, and a forward a lane already admitted is checked again at the outbound gate before it is sent. Some holds are first waited on at that gate and are checked when released there. This covers host rule holds, `approve_each` holds and a domain's first-use approval, on proxies and engines built with this release. It does not cover the kubectl write, MCP `approve_each`, push, Azure DevOps and credential holds. On a run started before this upgrade, a request already waiting for a person when a live egress edit denies its host can still be sent once approved. Sidecar proxies started after the upgrade re-check the deny. Revive or restart older runs if you need that at once. With more than one wardynd replica, a request already waiting at the organisation's engine on another replica can still be sent once approved, until that replica sees the edit (normally within seconds).
- `WARDYN_IDENTITY_NARROWING` now defaults to `enforce`, which changes three things.
  - An egress host approval by a unit or group decider without that host's `egress_host` grant is refused.
  - A restriction on another user type a person's sign-in matches now narrows them.
  - While any restriction names a user type other than a person's own, a person whose group snapshot is stale or truncated is refused (`403` `groups_snapshot_stale`), at launch and when reviving their own run. Under audit this was only an `unresolvable` alert row. The person refreshes their groups by signing in again or minting a new API token.
- Before upgrading, read the `approval.authority.alert` and `governance.restriction.alert` rows: each names an approval or a person this changes. Coming from 0.10.x, these rows don't exist yet: start 0.11 with `WARDYN_IDENTITY_NARROWING=audit`, read the rows, then unset it.
- To keep the audit-only behaviour, set `WARDYN_IDENTITY_NARROWING=audit` explicitly.
- `WARDYN_SPIRE_SELECTORS` now takes only the four run-entry selectors. A hand-set value with any other k8s selector, which earlier releases accepted, refuses boot; remove the extra selectors before you upgrade.
- Kubernetes below 1.30: with `k8s.enabled=true` and `k8s.runService.enabled=false`, an install that runs MCP servers in their own sandbox (`k8s.mcpOwnSandbox.enabled=true`, or `WARDYN_MCP_OWN_SANDBOX` on in `env` or `extraEnv`) renders the two Service admission policies while the chart manages them (`k8s.admissionPolicies.create`, which follows `k8s.rbac.create`), so the chart refuses to render. Upgrade the cluster first, or set `k8s.admissionPolicies.create=false` and apply equivalent policies yourself.

- Create no `assistant` API token until every wardynd replica runs 0.11.0-rc.7 or later, and revoke every `assistant` token before rolling any replica back to an earlier release. A replica of an earlier release does not know the kind and accepts such a token with its owner's ordinary API permissions. From 0.11.0-rc.8 a replica refuses that mint (`409` `assistant_token_peer_too_old`) while it sees an older server connected to the database, but that check does not replace this rule: a 0.11.0-rc.7 replica still mints, and a replica that is disconnected at that moment, starts later, or is older than 0.10.2 under another database login is not seen.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_schedules` to every role that was granted `UPDATE` on `run_queue`, other than that table's owner. If the app role
  is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES`
  step in Operations, grant it the same on the table as soon as the migration has run. Until then no schedule can be made,
  and a person's run tasks or credentials erasure fails until the grant is given.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_outage_terms` (`UPDATE` on its `proxy_pauses` column only, which migration `0424_run_outage_proxy_pauses` adds). They grant it to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the migration has run. Until then a run whose outage terms are not the default ones is refused at start, and a run on a connected runner cannot be leased: it does not start, or it stops when its current lease runs out. Without the `proxy_pauses` grant no run starts, revives or narrows its egress. They also grant `SELECT, INSERT, UPDATE, DELETE` on `run_github_token_seals` and `SELECT, INSERT` on `run_local_containment` to the same roles. Without the first a GitHub token mint fails for a run with a masking manifest, and a run's revoke records `broker_error` and writes no `credential.revoke` rows; without the second the runner's STATE page that reports a local containment is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, DELETE` on `identity_token_bindings` to every role that was granted `DELETE` on run_attach_leases, other than that table's owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then, without the `cp_heartbeat` grants the control-plane heartbeat fails with a warning and no server
  outage window is recorded. Without the `outage_windows` grants no outage window is recorded (each failure logs a
  warning), and a remote runner's fresh session is refused when the runner connects, since starting it ends the runner's
  link outage window; a session that resumes in its window with no actions pending skips that write and stays up. A
  server with no remote runners loses only the windows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0417_run_containers` grants `SELECT, INSERT, UPDATE, DELETE` on
  `run_containers` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no run
  starts, a revive that re-checks image admission fails, and a person's run_tasks erasure fails; give the grant, then
  run the erasure again.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `drive_reclaims`, and `SELECT, INSERT` on `drive_object_holds`, to every role that was granted `UPDATE` on the user
  drives table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up
  new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the
  migration has run. Until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on `inbound_federation` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT` on `inbound_trust_tokens` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0413_run_previews` grants `SELECT, INSERT, UPDATE, DELETE` on `run_previews` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_history_tombstones` to every role that was granted UPDATE on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the unit admins' audit view, the device audit ingest and erasing a person's recordings fail.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on
  `mac_disk_holds` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run that
  names a disk drive is refused at create and at Review, because the server cannot read the table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0416_machine_snapshots` grants `SELECT, INSERT` on `run_fork_sources`,
  `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts`, and
  `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, to every role that was granted `DELETE` on `run_attach_leases`,
  other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on each
  table as soon as the migration has run. The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover the three
  tables granted fewer verbs: the migrations take every other privilege on them away from every role but their owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `org_sites`, `org_site_pools` and `org_site_drives` to every role that was granted `UPDATE` on `runner_pools`, other than that table's owner. An install that granted by hand grants the new tables to the role that updates runner pools.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on
  `sweeper_families` to every role that was granted `UPDATE` on `sweeper_leader`, other than that table's owner. If the
  app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no
  replica leads the sweeps that run once.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_clone_status` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run's
  repository clone outcome is not recorded.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0426_run_moves` grants `SELECT, INSERT, UPDATE` on
  `run_moves`, `SELECT, INSERT` on `run_placements`, and `SELECT, INSERT, DELETE` on `run_sandbox_specs`, to every role
  that was granted `DELETE` on the attach leases table (run_attach_leases), other than that table's owner. If the app
  role is not one of those roles or a member of one, grant it the same on each table as soon as the migration has run.
  The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover these three tables: the migration takes every other
  privilege on them away from every role but their owner. Until the app role is granted `DELETE` on
  `run_sandbox_specs`, a terminal run's sealed spec is not deleted; its proxy config still is.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT` on `windows_licence_leases`, and
  `SELECT, INSERT, UPDATE, DELETE` on `windows_licence_pools`, `windows_licence_holders` and `windows_images`, to every role that
  was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, grant it the same on each table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in
  Operations no longer covers the leases, since the migration takes back every other grant on them. Seats are taken and
  freed only by the migrations' triggers, which run as the table owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_mcp_sandboxes` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run with
  an MCP server that starts from a command does not start.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `runner_walls` to every role that was granted `UPDATE` on `runners`, other than that table's owner. If the app role is
  not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step
  in Operations, grant it the same on the table as soon as the migration has run. Until then saving or reading a
  runner's walls fails.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0432_run_retention_receipts` grants `SELECT, INSERT, UPDATE` on `run_retention_receipts` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the run-history retention sweep deletes no runs, because each batch it deletes records its count in that table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0433_drive_reclaim_unknown_holders` grants `SELECT` on `drive_reclaim_unknown_holders` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every drive reclaim is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0444_pending_identity_revokes` grants `SELECT, INSERT, UPDATE, DELETE` on `pending_identity_revokes` to every role that was granted `DELETE` on `run_attach_leases`, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every assistant start is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0443_runner_session_holders` grants `SELECT, INSERT, UPDATE, DELETE` on
  `runner_session_holders`, `runner_peer_replicas` and `run_output_repair_audits` to every role that was granted `UPDATE`
  on `runner_inventories`, other than that table's owner. If the app role is not one of those roles or a member of one,
  and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the
  three tables as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0442_run_pause_revoke` grants `SELECT, INSERT, UPDATE` on `run_pause_revokes`, `run_pause_revoked_jtis` and `run_pause_owed_events` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the three tables as soon as the migration has run. Until then the stopped-pause credential checks, which read and write these tables, fail with a permission error.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0441_retired_governance_units` grants `SELECT, INSERT` on `retired_governance_units` to every role that was granted `DELETE` on the governance profiles table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no governance profile can be created or deleted.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0445_governance_unit_egress_candidates` grants `SELECT, INSERT, UPDATE, DELETE` on `governance_unit_egress_candidates` to every role that was granted `UPDATE` on `governance_units`, other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run. Until then no candidate allowlist can be set, cleared or read, and no run starts.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0449_egress_list_sources` grants `SELECT, INSERT, UPDATE, DELETE` on
  `egress_list_credentials`, `egress_list_sources` and `egress_list_bindings` to every role that was granted `UPDATE` on
  `governance_units`, other than that table's owner. If the app role is not one of those roles or a member of one, and
  does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the
  migration has run. Until then the `/governance/list-sources` routes fail, `GET /governance` answers 500, a warning is
  logged each minute, and the `wardyn_egress_list_sources_failing` gauge is absent.
- Migration `0450_egress_list_source_writes` lets a held change record the `put` operation, so a list source write that needs approval can be proposed. It also makes the database refuse a write that would change a field a list source keeps unless the list makes it, so a replica of an older release, during a rolling upgrade or after a rollback, cannot change that field: its edit fails. It adds no table and needs no grant, on a split-role install too.
- Going back to a release without list sources means restoring the pre-upgrade dump, as for any forward-only migration; first retire or revoke each Azure DevOps list token while this release still serves. A replica of an older release still running during the upgrade, or one booted on the migrated database with `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true`, cannot unbind a field, and the database keeps a bound field read-only to it, so remove every binding before such a boot ([docs/operations/egress-list-sources.md](docs/operations/egress-list-sources.md#rolling-back)).
- Set the runner chart's `labels` only after the control plane runs this release: an older one refuses the registration.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0451_runner_labels` grants `SELECT, INSERT, UPDATE, DELETE` on
  `runner_labels` to every role that was granted `UPDATE` on `runners`, other than that table's owner. If the app role is
  not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step
  in Operations, grant it the same on the table as soon as the migration has run. Until then the runner list and a
  label write fail with a server error; runs are not affected.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0452_runner_drains` grants `SELECT, INSERT, DELETE` on
  `runner_drains` to every role that was granted `UPDATE` on the runners table, other than its owner. If the app role is
  not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step
  in Operations, grant it the same on the table as soon as the migration has run. Until then no run can be placed on a
  registered runner, the runner lists and a runner's detail answer 500, a lost run's revive answers 503, and a drain
  cannot be set.
- Drain a runner only after every control-plane replica runs this release: a replica of an earlier release does not read
  drains and still places new runs on a drained runner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0453_drive_runner_places` grants `SELECT, INSERT, DELETE` on `drive_runner_places` to every role that was granted `UPDATE` on the runners table, other than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run.

### Known issues

- A runner's labels do not choose or restrict where a run is placed in this release, and pools have none, so a pool cannot be chosen or required by a label.
- With the Kubernetes agent-sandbox runtime (`k8s.agentSandbox.enabled`), the hold that starts a run's extra containers only after the proxy has confirmed the run's policy does not apply yet: that backend cannot hold the agent pod, so a deployment with `WARDYN_START_AFTER_READBACK=on` refuses a run placed there with `422` `request_field_unavailable` (field `containers`) instead of starting it held. The agent-sandbox path is planned for 0.11.1.

### Corrections to the 0.11.0-rc.8 notes

- Correction to the 0.11.0-rc.8 notes on the "Downloading the image" step: the browser lockdown's image check came in 0.11.0-rc.7, not in 0.11.0-rc.8. On Kubernetes the step lights while a run's image is pulled for a setup step that runs before the agent: the staging of a delivered secret, or that image check. Before, a run with a delivered secret read "Setting up the container" for the whole download.
- Correction to the 0.11.0-rc.8 notes on the Service admission policies: with the Kubernetes backend enabled and `k8s.runService.enabled=false`, the two Service admission policies are still needed when `k8s.mcpOwnSandbox.enabled=true` or when `WARDYN_MCP_OWN_SANDBOX` in `env` or `extraEnv` is enabled or cannot be resolved at render time. When the chart manages the policies (`k8s.admissionPolicies.create` defaults to `k8s.rbac.create`), rendering now requires Kubernetes 1.30 or later serving `admissionregistration.k8s.io/v1`, so an upgrade of such an install on an older cluster stops at render. Upgrade the cluster first, or apply equivalent policies under different names before setting `k8s.admissionPolicies.create=false`.
- Correction to the 0.11.0-rc.8 notes on rolling back: when rolling back across 0.11.0-rc.8 to a release without list sources, restore the dump taken before list sources were introduced, and before restoring it revoke each Azure DevOps list token in Azure DevOps, or retire each version in Wardyn and keep a release that serves list sources running until the retired copies have been removed after their grace period (about an hour). Restoring the dump is the supported rollback. For an rc.9-to-rc.8 rollback, keep the list tokens and bindings and restore the dump taken before the rc.9 upgrade. For a break-glass boot on the migrated database, also remove every binding while a release that serves list sources is still running and verify that none remain. If you unbind by updating an Azure DevOps source, do so before retiring its token because the update fetches the list again. An older release cannot unbind a field, and the database keeps a bound field read-only to it. See [Rolling back](docs/operations/egress-list-sources.md#rolling-back).
- Correction to the 0.11.0-rc.8 notes on `WARDYN_INTERNAL_MTLS`: an MCP server that was already running at the upgrade keeps a proxy with no certificate, so its requests are refused (`internal_peer_required`) until the server is restarted.
- Correction to the 0.11.0-rc.8 notes on `GET /api/v1/runners`: `network_policy` and `network_policy_checked_at` are also absent for a runner that has sent no verdict, and a check time more than one hour ahead of the answering replica's clock is left out.

## [0.11.0-rc.8] — 2026-11-30

### Added

- `GET /api/v1/runners` shows each Kubernetes runner's own NetworkPolicy verdict and check time (`network_policy`, `network_policy_checked_at`), as the runner reports them. They are absent when the answering replica cannot read the runner's caps. The console does not show them yet.
- High availability with registered runners is narrowed to what is left: with `WARDYN_PEER_URL` set, a launch, attach, exec, SSH, desktop, folders or revive served by a replica that does not hold the runner's session is passed to the one that does. The high availability page lists what stays on the holding replica. Tests with two replicas cover a launch, exec, attach and a capabilities read from a replica that does not hold the session; the other doors are checked by reading the code only. The setup row "Runners with several replicas" is information with `WARDYN_PEER_URL` set and the internal TLS listener on, and a warning with either missing.
- `WARDYN_SERVICE_TOKEN_MAX_TTL` (flag `-service-token-max-ttl`) caps the tokens a sponsor mints for a service identity, both kinds, in place of `WARDYN_API_TOKEN_MAX_TTL`, so they may outlive a person's tokens, up to 90 days. Off by default, which keeps today's rule; boot refuses a negative value or one above 90 days. A person's tokens and tokens exchanged under an inbound trust do not change.
- A service identity's token reads its own expiry from `GET /me`, as `token_expires_at` in the `service` block. A person's `/me` is unchanged.
- The Kubernetes runner chart, `wardyn-runnerd`, is now published as an OCI artifact beside the control-plane chart (`oci://ghcr.io/cjohnstoniv/charts/wardyn-runnerd`), signed by digest the same way, so each cluster can pin it with `--version`. `scripts/verify-release.sh` verifies both charts from 0.11.0-rc.8 and still verifies earlier releases, which carry one. The `WardynWorkload` CRD is still applied by hand on an upgrade.
- A unit's or the boundary's allowed or denied hosts can be kept from a file: an https URL, a GitHub repository or an Azure DevOps repository, refreshed on an interval. A field kept this way is read-only, a failed refresh keeps the last good list, and the console row and the `wardyn_egress_list_sources_failing` gauge show it. Scheduled refreshes and the clean-up of retired list credentials run on the elected sweep leader. Two refreshes of one source that overlap, as across a change of leader, never put an older list back: a refresh that read the source before another one committed is dropped, with nothing written. A write or an approval of the same file that a refresh or another write committed during its fetch, even a failed or unchanged one, is refused `409` with nothing written; the held change stays pending, and a retry or a second approval fetches the file again. A source's `fetched_at` is when its list was fetched. A repository URL that carries credentials is refused, and `PUT /governance/list-sources/{name}` refuses a binding or a token version before it fetches the list. Fetches through a proxy and GitHub fetches honour the boundary's host rules and the ten-second bound, and the console keeps the fields a list keeps read-only ([docs/operations/egress-list-sources.md](docs/operations/egress-list-sources.md)).
- An Azure DevOps list credential is masked in every form it is sent or stored in (the token, its encoded credential and its Basic header) before its first use, including on a replica that has just restarted, and a retired one stays masked through its grace. The clean-up never retires a staged credential that a pending change names, and a failed secret write logs its kind, never the store's text. A run or runner never reads a list credential: a runner-resident grant or SSH known-hosts file that names one is refused before the secret is read. A list credential is stored under a name that earlier releases reserve too, so a replica of an earlier release, beside a newer one or after a rollback, never lists, replaces, removes or hands it out as an ordinary secret ([docs/operations/egress-list-sources.md](docs/operations/egress-list-sources.md) says what to do before a rollback).

### Changed

- `WARDYN_IDENTITY_NARROWING` is now `enforce` by default. A unit or group decider needs the host's `egress_host` grant to approve an egress host request, and restrictions on every user type a person's sign-in matches apply. Set `WARDYN_IDENTITY_NARROWING=audit` to keep recording them only (#4073).
- The AI gateway run identity token is no longer experimental. Token format `1` is stable: within it claims are only added, never removed, renamed or given another type, and a gateway should ignore a claim it does not know. The key set keeps its address, `/.well-known/wardyn-experimental/gateway-jwks.json`, which is now stable; a move is announced a minor release ahead (#4071).
- On a run's Policy tab, what a wall preset, an agent's rules or the runner's walls changed now shows as one line per setting under its group ("Blocked hosts: changed by this runner's walls."), not as a chip on the first value, because the source is recorded per setting, not per value. The per-value "Added at start" and "Removed at start" marks are unchanged.

### Security

- A replica of this release no longer mints an `assistant` API token while it sees, among the database's connections, a server older than 0.11.0-rc.7, which would accept the token with its owner's ordinary API permissions. Each wardynd since 0.10.2 names its release in its database connections. A connection under the server's own database login that names none also counts, since a wardynd before 0.10.2 names none, and so does a `psql` session under that login until it closes. The mint answers `409` `assistant_token_peer_too_old` and the server's log names the connection; when the connections cannot be read it answers `503` `assistant_token_peers_unreadable`. This is a check at the mint, not a guarantee. It does not stop a 0.11.0-rc.7 replica minting, and it does not see a replica that is disconnected at that moment, that starts later, or that is older than 0.10.2 under another database login. The connection of a pod killed outright can block the mint until the database drops it at its TCP keepalive. The upgrade rule under Before you upgrade still holds.
- With `WARDYN_INTERNAL_MTLS` on, the proxy of an MCP server that starts from a command was served on its five control-plane routes, its credential lookups and token renewal among them, without the run's certificate. That proxy now presents the run's own X.509-SVID, from a second SPIRE entry per run that is created and deleted with the first, and its requests are held to that certificate in the same order and with the same refusals as the agent's proxy's. A pinned earlier proxy image refuses that config, so the server does not start until the proxy image is this release's.
- A pause that stops the agent left the run's MCP servers that start from a command running, with their secrets, their egress and a token that still resolved their credentials. The pause now ends each server's sandbox and proxy before its credential revoke. When a server's sandbox cannot be confirmed stopped, the pause answers `run_pause_stop_unconfirmed` and the run stays paused while Wardyn stops it again, and Resume starts nothing until it is stopped. A credential revoke the pause could not finish is tried again on every later pass, also while the sandbox's end keeps failing, until it completes. The pause also revokes the servers' tokens, which fail on every route once the revoke lands; until then they are refused (`run_token_prior_epoch`) on every route but the decision report. A Restart starts nothing while the pause holds. Resume starts each server again under a fresh token, and the token from before the pause is not served again.

### Fixed

- The Walls candidate allowlist counts now include brokered calls to Wardyn's own control plane, which the audit rows already mark `brokered`. Those calls still stay out of the host map.
- The Walls time slider on a run offers only the last 15 minutes, as its label says. Before, a run reopened after the stream had been quiet for a while kept its old moments beside the new one, and a slider left open after a disconnect never dropped the ones that had aged out.
- The Wardyn boundary's review table now has a row for the written reasons of broad allowlist entries. It names the entries whose reasons the draft adds, changes or clears, so a save that changes only reasons no longer reads as a review where every row is unchanged.
- The reasons section now reads an allowlist entry as the proxy does, so `s3.amazonaws.com:443.` and `s3.amazonaws.com..` are treated as the shared host they are and ask for a reason, and a port outside 1 to 65535 is no longer taken off the entry.
- A new unit's allowed-hosts section shows the title "Allowed hosts" until the unit has a name, with no trailing separator.
- On Kubernetes, the "Downloading the image" step now lights while a run's image is pulled for a setup step that runs before the agent: the staging of a delivered secret, or the browser lockdown's image check that this release adds. Before, a run with a delivered secret read "Setting up the container" for the whole download.
- When an approve is refused because walls block the host, the run page's live approvals strip now keeps Approve off for that request, and Deny on, until you leave the run page, whether the refusal came on the strip or on the run's Approvals tab. Before, Approve stayed on until the list marked the host, for good when the list did not mark it, and again after a switch of tabs. Approvals and a run's Approvals tab now do the same for a refusal by the Wardyn boundary, a unit's restriction or an organisation's rules for an agent, and a run's Approvals tab also for a refusal made on the strip.
- Helm: with `k8s.runService.enabled=false`, the chart no longer drops the runs Role's `services` and `endpointslices` verbs and the two Service admission policies while MCP servers run in their own sandbox. Each such server and its proxy get a Service and an EndpointSlice whatever the run Service setting, so on the chart's own Role those servers failed. The new value `k8s.mcpOwnSandbox.enabled` (default `false`) sets `WARDYN_MCP_OWN_SANDBOX`; with it on, or with that name on in `env` or `extraEnv`, the chart keeps the verbs and renders both policies.
- Helm: with `k8s.runService.enabled=false`, the chart now also keeps the runs Role's `services` and `endpointslices` verbs and the two Service admission policies when `WARDYN_MCP_OWN_SANDBOX` in `env` or `extraEnv` holds a `$(VAR)` reference. The kubelet expands the reference at pod start, so the chart cannot tell whether MCP servers will run in their own sandbox, and it treats the value as on, as it does for `valueFrom`. Before, such a value rendered a Role without the verbs.
- On Kubernetes, a run's "Downloading the image" step now shows while the agent container's image is being pulled, even when the browser lockdown's image check has already pulled and started before it. The step now follows the newest image event across those containers rather than the first one it reads.

### Documentation

- A new Many clusters page gives one reference layout for one control plane and many runner clusters, with its limits. The SDK page states the run-create size limits, and the warm pool pages say a warmed pod is never handed to a run while the start check needs a held pod.

### Before you upgrade

- `WARDYN_IDENTITY_NARROWING` now defaults to `enforce`, which changes three things.
  - An egress host approval by a unit or group decider without that host's `egress_host` grant is refused.
  - A restriction on another user type a person's sign-in matches now narrows them.
  - While any restriction names a user type other than a person's own, a person whose group snapshot is stale or truncated is refused (`403` `groups_snapshot_stale`), at launch and when reviving their own run. Under audit this was only an `unresolvable` alert row. The person refreshes their groups by signing in again or minting a new API token.
- Before upgrading, read the `approval.authority.alert` and `governance.restriction.alert` rows: each names an approval or a person this changes. Coming from 0.10.x, these rows don't exist yet: start 0.11 with `WARDYN_IDENTITY_NARROWING=audit`, read the rows, then unset it.
- To keep the audit-only behaviour, set `WARDYN_IDENTITY_NARROWING=audit` explicitly.
- `WARDYN_SPIRE_SELECTORS` now takes only the four run-entry selectors. A hand-set value with any other k8s selector, which earlier releases accepted, refuses boot; remove the extra selectors before you upgrade.
- Kubernetes below 1.30: an install with `k8s.runService.enabled=false` that turns on `WARDYN_MCP_OWN_SANDBOX` in `env` or `extraEnv` now renders the two Service admission policies, so the chart refuses to render. Upgrade the cluster first, or set `k8s.admissionPolicies.create=false` and apply equivalent policies yourself.

- Create no `assistant` API token until every wardynd replica runs 0.11.0-rc.7 or later, and revoke every `assistant` token before rolling any replica back to an earlier release. A replica of an earlier release does not know the kind and accepts such a token with its owner's ordinary API permissions. From 0.11.0-rc.8 a replica refuses that mint (`409` `assistant_token_peer_too_old`) while it sees an older server connected to the database, but that check does not replace this rule: a 0.11.0-rc.7 replica still mints, and a replica that is disconnected at that moment, starts later, or is older than 0.10.2 under another database login is not seen.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_schedules` to every role that was granted `UPDATE` on `run_queue`, other than that table's owner. If the app role
  is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES`
  step in Operations, grant it the same on the table as soon as the migration has run. Until then no schedule can be made,
  and a person's run tasks or credentials erasure fails until the grant is given.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_outage_terms` (`UPDATE` on its `proxy_pauses` column only, which migration `0424_run_outage_proxy_pauses` adds). They grant it to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the migration has run. Until then a run whose outage terms are not the default ones is refused at start, and a run on a connected runner cannot be leased: it does not start, or it stops when its current lease runs out. Without the `proxy_pauses` grant no run starts, revives or narrows its egress. They also grant `SELECT, INSERT, UPDATE, DELETE` on `run_github_token_seals` and `SELECT, INSERT` on `run_local_containment` to the same roles. Without the first a GitHub token mint fails for a run with a masking manifest, and a run's revoke records `broker_error` and writes no `credential.revoke` rows; without the second the runner's STATE page that reports a local containment is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, DELETE` on `identity_token_bindings` to every role that was granted `DELETE` on run_attach_leases, other than that table's owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then, without the `cp_heartbeat` grants the control-plane heartbeat fails with a warning and no server
  outage window is recorded. Without the `outage_windows` grants no outage window is recorded (each failure logs a
  warning), and a remote runner's fresh session is refused when the runner connects, since starting it ends the runner's
  link outage window; a session that resumes in its window with no actions pending skips that write and stays up. A
  server with no remote runners loses only the windows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0417_run_containers` grants `SELECT, INSERT, UPDATE, DELETE` on
  `run_containers` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no run
  starts, a revive that re-checks image admission fails, and a person's run_tasks erasure fails; give the grant, then
  run the erasure again.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `drive_reclaims`, and `SELECT, INSERT` on `drive_object_holds`, to every role that was granted `UPDATE` on the user
  drives table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up
  new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the
  migration has run. Until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on `inbound_federation` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT` on `inbound_trust_tokens` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0413_run_previews` grants `SELECT, INSERT, UPDATE, DELETE` on `run_previews` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_history_tombstones` to every role that was granted UPDATE on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the unit admins' audit view, the device audit ingest and erasing a person's recordings fail.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on
  `mac_disk_holds` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run that
  names a disk drive is refused at create and at Review, because the server cannot read the table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0416_machine_snapshots` grants `SELECT, INSERT` on `run_fork_sources`,
  `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts`, and
  `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, to every role that was granted `DELETE` on `run_attach_leases`,
  other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on each
  table as soon as the migration has run. The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover the three
  tables granted fewer verbs: the migrations take every other privilege on them away from every role but their owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `org_sites`, `org_site_pools` and `org_site_drives` to every role that was granted `UPDATE` on `runner_pools`, other than that table's owner. An install that granted by hand grants the new tables to the role that updates runner pools.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on
  `sweeper_families` to every role that was granted `UPDATE` on `sweeper_leader`, other than that table's owner. If the
  app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no
  replica leads the sweeps that run once.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_clone_status` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run's
  repository clone outcome is not recorded.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0426_run_moves` grants `SELECT, INSERT, UPDATE` on
  `run_moves`, `SELECT, INSERT` on `run_placements`, and `SELECT, INSERT, DELETE` on `run_sandbox_specs`, to every role
  that was granted `DELETE` on the attach leases table (run_attach_leases), other than that table's owner. If the app
  role is not one of those roles or a member of one, grant it the same on each table as soon as the migration has run.
  The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover these three tables: the migration takes every other
  privilege on them away from every role but their owner. Until the app role is granted `DELETE` on
  `run_sandbox_specs`, a terminal run's sealed spec is not deleted; its proxy config still is.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT` on `windows_licence_leases`, and
  `SELECT, INSERT, UPDATE, DELETE` on `windows_licence_pools`, `windows_licence_holders` and `windows_images`, to every role that
  was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, grant it the same on each table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in
  Operations no longer covers the leases, since the migration takes back every other grant on them. Seats are taken and
  freed only by the migrations' triggers, which run as the table owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_mcp_sandboxes` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run with
  an MCP server that starts from a command does not start.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `runner_walls` to every role that was granted `UPDATE` on `runners`, other than that table's owner. If the app role is
  not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step
  in Operations, grant it the same on the table as soon as the migration has run. Until then saving or reading a
  runner's walls fails.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0432_run_retention_receipts` grants `SELECT, INSERT, UPDATE` on `run_retention_receipts` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the run-history retention sweep deletes no runs, because each batch it deletes records its count in that table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0433_drive_reclaim_unknown_holders` grants `SELECT` on `drive_reclaim_unknown_holders` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every drive reclaim is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0444_pending_identity_revokes` grants `SELECT, INSERT, UPDATE, DELETE` on `pending_identity_revokes` to every role that was granted `DELETE` on `run_attach_leases`, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every assistant start is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0443_runner_session_holders` grants `SELECT, INSERT, UPDATE, DELETE` on
  `runner_session_holders`, `runner_peer_replicas` and `run_output_repair_audits` to every role that was granted `UPDATE`
  on `runner_inventories`, other than that table's owner. If the app role is not one of those roles or a member of one,
  and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the
  three tables as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0442_run_pause_revoke` grants `SELECT, INSERT, UPDATE` on `run_pause_revokes`, `run_pause_revoked_jtis` and `run_pause_owed_events` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the three tables as soon as the migration has run. Until then the stopped-pause credential checks, which read and write these tables, fail with a permission error.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0441_retired_governance_units` grants `SELECT, INSERT` on `retired_governance_units` to every role that was granted `DELETE` on the governance profiles table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no governance profile can be created or deleted.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0445_governance_unit_egress_candidates` grants `SELECT, INSERT, UPDATE, DELETE` on `governance_unit_egress_candidates` to every role that was granted `UPDATE` on `governance_units`, other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run. Until then no candidate allowlist can be set, cleared or read, and no run starts.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0449_egress_list_sources` grants `SELECT, INSERT, UPDATE, DELETE` on
  `egress_list_credentials`, `egress_list_sources` and `egress_list_bindings` to every role that was granted `UPDATE` on
  `governance_units`, other than that table's owner. If the app role is not one of those roles or a member of one, and
  does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the
  migration has run. Until then the `/governance/list-sources` routes fail, `GET /governance` answers 500, a warning is
  logged each minute, and the `wardyn_egress_list_sources_failing` gauge is absent.
- Migration `0450_egress_list_source_writes` lets a held change record the `put` operation, so a list source write that needs approval can be proposed. It also makes the database refuse a write that would change a field a list source keeps unless the list makes it, so a replica of an older release, during a rolling upgrade or after a rollback, cannot change that field: its edit fails. It adds no table and needs no grant, on a split-role install too.
- Going back to a release without list sources means restoring the pre-upgrade dump, as for any forward-only migration; first retire or revoke each Azure DevOps list token while this release still serves. A replica of an older release still running during the upgrade, or one booted on the migrated database with `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true`, cannot unbind a field, and the database keeps a bound field read-only to it, so remove every binding before such a boot ([docs/operations/egress-list-sources.md](docs/operations/egress-list-sources.md#rolling-back)).

### Known issues

- A registered runner cannot be drained in this release. Until draining comes in 0.11.0-rc.9, remove the runner from its pools before maintenance, as the Many clusters page describes.
- Runners and pools have no labels in this release, so a pool cannot be chosen or required by a label. Labels come in 0.11.0-rc.9.
- An organisation's own cluster runner cannot mount a drive that is a persistent volume claim (PVC) in this release; it takes only runs whose drives are bound to it. Drives of that kind for organisation runners come in 0.11.0-rc.9.
- With more than one replica, each replica masks a list token staged on another at its next mask pass that reads the token. A pass that cannot read the token retries at the next pass, which runs every minute. List tokens never enter runs or runners. Masking on every replica at once is planned for 0.11.1.

### Corrections to earlier notes

- Missing from the 0.11.0-rc.7 notes: 0.11.0-rc.7 carries every fix in 0.10.6, which 0.11.0-rc.6 did not include, among them the boundary and deciders write race and `WARDYN_CLI_SIGN_IN_REQUIRE_CODE`. A database that has run 0.10.6 can upgrade to 0.11.0-rc.7 or later, but not to 0.11.0-rc.6.
- Missing from the 0.11.0-rc.7 notes: the Walls screen opens on the organisation view; the CLI sign-in can require the code the terminal prints to be typed into the browser (`WARDYN_CLI_SIGN_IN_REQUIRE_CODE`, off by default); a forwarded output stream's refusal is passed on as a refusal; and runner start retries for up to two seconds while a containment probe holds the runner's lifecycle lock, instead of failing at once.
- Correction to the 0.11.0-rc.7 notes on declines: declining an `approve_each` MCP call or a held kubectl write makes the current run proxy refuse identical retries. For a held host-rule request, **Deny once** lets the same proxy ask again on the next identical request, and **Deny for this run** makes it refuse identical retries. In all three cases, a replacement proxy for the same run, for example after a revive, asks again.
- Correction to the 0.11.0-rc.7 notes: the assistant settings and the super admin's purpose switches shipped in 0.11.0-rc.1. An `assistant` token can also call `GET /api/v1/me/assistant`; every other route outside the tools answers `assistant_scope`. Not every `egress.allow` row carries the candidate list's revision and verdict: the upstream proxy's start-up row has neither.
- Correction to the 0.11.0-rc.7 notes on high availability: they said replica clocks must agree to within 30 seconds. The limit is 10 seconds: a peer token expires 20 seconds ahead on the sender's clock, and the receiver refuses one more than 30 seconds ahead on its own.

- Correction to the 0.11.0-rc.5 notes on `k8s.runService.enabled`. With it off, the runs Role still needs the `services` and `endpointslices` verbs, and the two Service admission policies are still needed, while `WARDYN_MCP_OWN_SANDBOX` is on: each MCP server in its own sandbox gets a Service and an EndpointSlice. Only with both off does an install need none of them. The chart now follows both.

## [0.11.0-rc.7] — 2026-11-29

### Added

- The AI assistant drafts runs, unit changes and templates from a chat, and explains a change waiting for approval, using each person's own model credential when the provider takes one (#1993).
- A super admin turns each assistant purpose on and marks the providers and models. A change that widens the settings is held for a second super admin.
- The composer shows what will be sent before it starts. A repository draft reads a fixed list of root build files after a scan for well-known secret formats.
- A new `assistant` API token kind and `wardyn assistant tools` and `call` let your own agent run the assistant's read-only tools. Other routes answer `assistant_scope`.
- The audit trail records assistant settings, sessions, turns and build-file reads. A save drafted with the assistant is marked in its own audit row.
- A unit can have a candidate egress allowlist (`PUT /governance/units/{id}/egress-candidate`, migration `0445_governance_unit_egress_candidates`) that is checked against every allowed request of its runs without enforcing anything: each `egress.allow` row records the list's revision and `listed`, `would_deny` or `brokered`, and Walls counts them per unit. A proxy from an earlier release refuses the runs of a unit that has one; clearing the candidate undoes that.
- A wildcard or shared-host entry on a unit's or the Wardyn boundary's allowlist needs a written reason (`domain_reasons`, migration `0446_governance_domain_reasons`; extra shared hosts in `WARDYN_EGRESS_REASON_PATTERNS`). A save adding one without a reason is refused with `domain_reason_required`; entries saved before keep working. Each run records the reasons it started with, shown to security admins on its audit row and walls, never to its owner.

### Changed

- Known issue: an egress allowlist cannot yet be read from an external list, such as a file in a GitHub or Azure DevOps repository; that is planned for a later 0.11.0 release candidate.
- `WARDYN_PUSH_HOLD_REMOVALS` is now on by default. A push to GitHub or Azure DevOps that removes a file matching `require_review_paths` from a branch it updates, by deleting it, renaming it out or replacing a directory above it with a file, is now held for approval like one that changes it. An unattended run is refused instead, unless its policy sets `push_rules.hold_unattended` to `hold`. Other hosts are unchanged. On a `git_pat` remote the broker cannot read, every push that moves an existing branch (under `refs/heads/`) is held, or refused on an unattended run unless its policy sets `hold_unattended` to `hold`, whatever it changes. Only a run with review paths (in its policy or a push rule set) carries the setting, so the organisation refuses such a run on a runner older than 0.10.4 and no other. Set `WARDYN_PUSH_HOLD_REMOVALS=false` to stop holding removals (#4119).
- Agent-sandbox backend: boot refuses, naming the versions the cluster serves, when `agents.x-k8s.io/v1beta1` is missing, and warns when that group also serves or prefers another version. With a platform template set, it checks `extensions.agents.x-k8s.io` the same way. A `Sandbox` is created with strict field validation, so an unknown field refuses the run instead of being dropped. Supported versions, and what remains before the backend is no longer experimental: docs/operations/kubernetes-agent-sandbox.md.

### Security

- On Kubernetes, warm pools no longer delete a pod because of its name. A pod in the runs namespace that held the name of a pool's next placeholder (`wardyn-warm-<pool>-<n>`) was deleted when the pool reached that name. A pod that already holds a placeholder's name is now judged only while it carries `wardyn.component=warm` and that pool's `wardyn.warm-pool` label, and its delete is bound to the version read, so a pod relabelled in between is spared; any other is left alone, and the pool logs a warning and waits 5 minutes. That includes a placeholder whose `wardyn.component` label was removed after its create, once a pass's list no longer sees it: it now stays, outside `wardyn-warm-deny`, until it is deleted by hand. The passes that find placeholders by that label still act on what their list saw, as before. A NetworkPolicy named `wardyn-warm-deny` without both of Wardyn's labels, `wardyn.managed=true` and `wardyn.component=warm`, is never deleted either, even with exactly the deny-all rules, and no placeholder is made while it holds the name (#4401).
- When two identical held requests each raised their own approval at about the same moment (an `approve_each` MCP call, a request a host rule holds, or a held kubectl write), the run proxy made the later one wait on the earlier one's approval. A request whose own approval a person declined could then be sent on the other one, and its audit row named that approval. Each held request now waits on, is sent under, and is audited with the approval it raised. A decline for the run of any approval the proxy raised for a request it held, and keeps track of, now refuses every matching request for the rest of the run, even one whose own approval then says yes: before a request is sent on a yes, the proxy reads every other such approval still open, and keeps the request waiting while one cannot be read. A request refused this way names the decline; for an `approve_each` call with an operation key, that holds for the approvals raised under the same key. In a few narrow cases a later matching request may still ask a person again, but a yes to it is refused the same way and nothing is sent.
- A person's decline of an `approve_each` MCP call holds for the rest of the run, but an identical call could still be sent if it was already waiting under another operation key and its own approval then said yes, or if it found an approval already given at the moment the decline was recorded. The run proxy now checks the decline in the same step that spends the approval, so no call is sent after a decline recorded before that step.
- When a credential hold (a re-authentication, or an Azure DevOps capability approval) put its new credential on the run proxy, another request could read that credential a moment before it was registered for masking, so an error or log line written in that moment could show it unmasked. The credential is now registered for masking before it is put in place.
- A governance change approved, rejected or withdrawn from a browser session that was signed out, revoked or turned off while the request was in flight is now refused inside the decision, with the answer the session's next request would get. Only an API token was read again there before.
- A run that waited in a pool's queue is now held at its start to the unit pins of the workspaces and components it attaches as they stand then. A workspace pinned, moved or made strict while the run waited used to be judged as it was at the launch, which could start an issuer portal's person's run with no membership.
- Extending, renewing, resuming, reviving, restarting or moving a run in a unit that uses a strict workspace or an organisation component pinned to a unit now needs a membership in that resource's unit or a unit under it, as its launch did: the owner's own when the owner asks, and when anyone else does (a renewal, an approver's or the sweep's resume, an admin restart, a move) also a row there that could hold the owner (their user id, their user type, everyone or any group, never an email row). A membership kept in a unit above it used to be enough. A run in a unit whose recorded workspace or organisation component has since been deleted is refused there too, whoever launched it.
- A run with no unit, or in the Default unit a restriction put it in, is now held to its strict workspaces' and pinned organisation components' units at these steps too when it was launched governed, and is refused there once a workspace or organisation component it recorded is deleted, whoever launched it. Each run now records whether its launch was governed, and a queued run records it again at its start, so an admin's run launched outside governance meets no pin whoever resumes, renews or restarts it.
- On Kubernetes, with `WARDYN_BROWSER_LOCKDOWN=on`, a run is now refused before its agent starts when its image ships `/etc/chromium/policies/managed`, or when `/`, `/etc`, `/etc/chromium` or `/etc/chromium/policies` in it is a link, is not owned by root, is writable by group or others, or is closed to the agent. Before, such an image let the agent move the browser policy aside, kept the policy from the browser, or had its own policy directory hidden. The check runs the image's own `sh` and `ls`, so an image without them is refused too (#2970).

### Fixed

- On Kubernetes, a computer folder whose place in the sandbox is on no volume the agent's container mounts (the work folder of a run with a disk size, or a drive) now fails its first sync with that reason, and the agent is not started, whatever the run's `data_out` rule or `deny_pull`. Before, the folder was copied where the agent never looked, so the agent started on an empty or missing folder. A Kubernetes runner needs this release for the check (#4248, #4254).
- On Kubernetes, `wardyn sync` into a run that holds its agent for a local folder's first sync is now refused when the folder is on no volume the agent's container mounts (the work folder of a run with a disk size, or a drive). A refused sync into the held folder fails the run at once with that reason, and the agent is not started. Before, the files were copied where the agent never looked, and the agent started without them. A Kubernetes runner needs this release for the check (#4437).
- On Kubernetes, `POST /runs/{id}/exec` into a task run whose agent has not started yet, a background run included, now answers `409 run_exec_unavailable` until it starts; a step that sends a command as soon as the run is running should try again on that answer. A Files panel upload into such a run is refused (`409 desktop_transfer_unavailable`) when `~/Transfers` is on no volume the agent's container mounts. Before, both ran in a container the agent does not share and answered success, and what they wrote outside the agent's volumes never reached it. Interactive runs and other substrates are unchanged. A Kubernetes runner needs this release for the upload check (#4442).
- A run whose insert answered an error after the run was stored (a database reply lost after the commit) no longer holds a run slot for about an hour. A new run, a sign-in, a source scan and a site-config probe now fail that run at once and revoke its identity; before, it stayed pending until the never-dispatched check failed it. A run that would have waited in a pool's queue is now ended instead of waiting and starting later (#4436).
- A launch that stored no row now revokes the identity it minted.
- An assistant start whose run insert answered an error after the run was stored (a database reply lost after the commit) now fails that run and revokes its identity. Before, it revoked the identity and dropped the record of the owed revoke, but left the run pending with no session, counted as a live run until the never-dispatched check failed it about an hour later. When the run cannot be read back, the run watcher revokes the identity only if no run was stored (#4359).
- When a member's home is the Default unit and they hold a temporary elevation, New run now offers both units, so they can switch back home after picking the elevation. The governance preview (`POST /governance/check`) also lists the Default unit alongside the elevation. A member with no live elevation sees the same choices as before.
- The placement preview (`POST /governance/check`) now says, with `portal_pins_not_included`, when a previewed subject is an issuer portal's person: the preview leaves out the portal's unit pin, so a run through the portal may land in another unit.
- An assistant session started with a target id in upper case, braces or another accepted uuid form now marks the save drafted in it; before, such a save was not marked.
- An approval for a host that the run's wall preset, a runner's walls, a unit's restriction, the Wardyn boundary or an organisation's rules for an agent block no longer says your walls block it. The card names the walls that do. Its Why card shows who owns them and, where known, who can change them or how to ask.
- AI composer: a new draft can now start from a repository. The composer's first page offers a workspace and one of its repositories, the build files the server fetched are listed by name and size, and nothing is sent to the provider until you press Send files. Before, neither step was shown, so a draft could not be made from a repository (#4435).
- On Kubernetes, a run whose agent pod fails in a setup step before the agent starts (staging a delivered secret, or pulling the image for it) now fails at once with that step's error, not at the start timeout.

### Before you upgrade

- `WARDYN_PUSH_HOLD_REMOVALS` is now on by default. A push whose only match with `require_review_paths` is a removal from a branch it updates was forwarded by 0.10.x and is now held, or refused on an unattended run unless its policy sets `hold_unattended` to `hold`. On a `git_pat` GitHub or Azure DevOps remote the broker cannot read (an Azure DevOps `_git/_full/` spelling or any Azure DevOps Server remote), every push that moves an existing branch (under `refs/heads/`) is held, whether or not it removes a matching path, or refused when the run is unattended and its `hold_unattended` is not `hold`. Set `WARDYN_PUSH_HOLD_REMOVALS=false` to keep the 0.10.x behaviour.
- A run with review paths (in its policy or a push rule set) now carries the removal setting to its runner, and so does a revive of a run stored without the setting when it has review paths, such as a run dispatched by 0.10.x. The organisation refuses such a run on a runner older than 0.10.4 (`runner_proxy_setting_unsupported`), so upgrade every runner to 0.10.4 or later before the server, or set `WARDYN_PUSH_HOLD_REMOVALS=false` until you have. Otherwise a revive of a run dispatched by 0.10.x that has review paths is refused on such a runner. A run with no review paths is not affected.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_schedules` to every role that was granted `UPDATE` on `run_queue`, other than that table's owner. If the app role
  is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES`
  step in Operations, grant it the same on the table as soon as the migration has run. Until then no schedule can be made,
  and a person's run tasks or credentials erasure fails until the grant is given.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_outage_terms` (`UPDATE` on its `proxy_pauses` column only, which migration `0424_run_outage_proxy_pauses` adds). They grant it to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the migration has run. Until then a run whose outage terms are not the default ones is refused at start, and a run on a connected runner cannot be leased: it does not start, or it stops when its current lease runs out. Without the `proxy_pauses` grant no run starts, revives or narrows its egress. They also grant `SELECT, INSERT, UPDATE, DELETE` on `run_github_token_seals` and `SELECT, INSERT` on `run_local_containment` to the same roles. Without the first a GitHub token mint fails for a run with a masking manifest, and a run's revoke records `broker_error` and writes no `credential.revoke` rows; without the second the runner's STATE page that reports a local containment is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, DELETE` on `identity_token_bindings` to every role that was granted `DELETE` on run_attach_leases, other than that table's owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then, without the `cp_heartbeat` grants the control-plane heartbeat fails with a warning and no server
  outage window is recorded. Without the `outage_windows` grants no outage window is recorded (each failure logs a
  warning), and a remote runner's fresh session is refused when the runner connects, since starting it ends the runner's
  link outage window; a session that resumes in its window with no actions pending skips that write and stays up. A
  server with no remote runners loses only the windows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0417_run_containers` grants `SELECT, INSERT, UPDATE, DELETE` on
  `run_containers` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no run
  starts, a revive that re-checks image admission fails, and a person's run_tasks erasure fails; give the grant, then
  run the erasure again.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `drive_reclaims`, and `SELECT, INSERT` on `drive_object_holds`, to every role that was granted `UPDATE` on the user
  drives table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up
  new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the
  migration has run. Until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on `inbound_federation` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT` on `inbound_trust_tokens` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0413_run_previews` grants `SELECT, INSERT, UPDATE, DELETE` on `run_previews` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_history_tombstones` to every role that was granted UPDATE on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the unit admins' audit view, the device audit ingest and erasing a person's recordings fail.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on
  `mac_disk_holds` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run that
  names a disk drive is refused at create and at Review, because the server cannot read the table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0416_machine_snapshots` grants `SELECT, INSERT` on `run_fork_sources`,
  `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts`, and
  `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, to every role that was granted `DELETE` on `run_attach_leases`,
  other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on each
  table as soon as the migration has run. The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover the three
  tables granted fewer verbs: the migrations take every other privilege on them away from every role but their owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `org_sites`, `org_site_pools` and `org_site_drives` to every role that was granted `UPDATE` on `runner_pools`, other than that table's owner. An install that granted by hand grants the new tables to the role that updates runner pools.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on
  `sweeper_families` to every role that was granted `UPDATE` on `sweeper_leader`, other than that table's owner. If the
  app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no
  replica leads the sweeps that run once.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_clone_status` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run's
  repository clone outcome is not recorded.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0426_run_moves` grants `SELECT, INSERT, UPDATE` on
  `run_moves`, `SELECT, INSERT` on `run_placements`, and `SELECT, INSERT, DELETE` on `run_sandbox_specs`, to every role
  that was granted `DELETE` on the attach leases table (run_attach_leases), other than that table's owner. If the app
  role is not one of those roles or a member of one, grant it the same on each table as soon as the migration has run.
  The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover these three tables: the migration takes every other
  privilege on them away from every role but their owner. Until the app role is granted `DELETE` on
  `run_sandbox_specs`, a terminal run's sealed spec is not deleted; its proxy config still is.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT` on `windows_licence_leases`, and
  `SELECT, INSERT, UPDATE, DELETE` on `windows_licence_pools`, `windows_licence_holders` and `windows_images`, to every role that
  was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, grant it the same on each table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in
  Operations no longer covers the leases, since the migration takes back every other grant on them. Seats are taken and
  freed only by the migrations' triggers, which run as the table owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_mcp_sandboxes` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run with
  an MCP server that starts from a command does not start.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `runner_walls` to every role that was granted `UPDATE` on `runners`, other than that table's owner. If the app role is
  not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step
  in Operations, grant it the same on the table as soon as the migration has run. Until then saving or reading a
  runner's walls fails.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0432_run_retention_receipts` grants `SELECT, INSERT, UPDATE` on `run_retention_receipts` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the run-history retention sweep deletes no runs, because each batch it deletes records its count in that table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0433_drive_reclaim_unknown_holders` grants `SELECT` on `drive_reclaim_unknown_holders` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every drive reclaim is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0444_pending_identity_revokes` grants `SELECT, INSERT, UPDATE, DELETE` on `pending_identity_revokes` to every role that was granted `DELETE` on `run_attach_leases`, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every assistant start is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0443_runner_session_holders` grants `SELECT, INSERT, UPDATE, DELETE` on
  `runner_session_holders`, `runner_peer_replicas` and `run_output_repair_audits` to every role that was granted `UPDATE`
  on `runner_inventories`, other than that table's owner. If the app role is not one of those roles or a member of one,
  and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the
  three tables as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0442_run_pause_revoke` grants `SELECT, INSERT, UPDATE` on `run_pause_revokes`, `run_pause_revoked_jtis` and `run_pause_owed_events` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the three tables as soon as the migration has run. Until then the stopped-pause credential checks, which read and write these tables, fail with a permission error.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0441_retired_governance_units` grants `SELECT, INSERT` on `retired_governance_units` to every role that was granted `DELETE` on the governance profiles table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no governance profile can be created or deleted.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0445_governance_unit_egress_candidates` grants `SELECT, INSERT, UPDATE, DELETE` on `governance_unit_egress_candidates` to every role that was granted `UPDATE` on `governance_units`, other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run. Until then no candidate allowlist can be set, cleared or read, and no run starts.
- A unit's candidate allowlist needs this release's proxy image and, on a runner, this release's wardyn-runnerd. A pinned earlier proxy refuses the config of a run whose unit has one, and an earlier runner is refused it (`runner_proxy_setting_unsupported`), so that run does not start there. Runs of every other unit are unchanged. Move the proxy image and upgrade runners first, or clear the candidate.
- A held unit or boundary change that was waiting at upgrade and adds a wildcard or shared-host entry is refused when approved (`domain_reason_required`). Propose it again with a reason.
- A live run whose recorded workspace has been deleted, pinned or not, can no longer be extended or resumed (`409` `unit_membership_gone`; a resumed run stays paused), have its service lease renewed (a denied `run.end.set` row, and the run ends at its lease), be revived or restarted (`409` `unit_membership_gone`, with `arm` `workspace_gone` on the `run.revive` row) or be moved to another runner (`403` `move_destination_refused`). Start a new run without that workspace. A run whose organisation component was deleted meets the same steps with `component_gone`, and a move with `move_destination_refused`.
- Runs that use a strict workspace or an organisation component pinned to a unit are now held to a membership in that resource's unit or one under it, whatever unit the run is in (none and the Default unit included), and for a workspace the run's policy reaches through a source as well as one it attaches. This applies at extension, lease renewal, resume (an approval's, the sweep's or the owner's), revive, admin restart and a move to another runner. A run launched outside governance (the admin token, local mode, an admin while admin runs are not governed) is exempt from the pins. A run created before this release counts as outside governance only when it has no unit or is operator-owned; a governed person's older run in a unit is held to the pins. Before upgrading, find the live runs whose owner holds no such membership: they will need a new run. During a rolling upgrade, a queued run that a replica still on the older release starts keeps whatever its enqueue recorded, or nothing when an older replica queued it, so an admin demoted while it waited still counts as launched outside governance. Finishing the rollout governs the starts that follow; it never rewrites a record an older replica left, and a run with no record falls to the rule above for a run created before this release (outside governance only when it is operator-owned or has no unit).
- During a rolling upgrade, a replica still on the earlier release cannot approve a held unit or boundary change that carries written reasons for its allowlist entries: it refuses the change as invalid. Finish the upgrade, or approve such changes on an upgraded replica.

### Corrections to earlier notes

- Correction to the 0.11.0-rc.6 notes on MCP servers in their own sandbox. A command (local) MCP server is refused with `mcp_own_sandbox_unsupported` on a site with an upstream proxy, and also on a macOS VM, a Linux VM or a person's own runner.
- Missing from the 0.11.0-rc.6 notes: the Walls screen in the console (`/admin/walls`).
- Missing from the 0.11.0-rc.6 notes: under high availability each server replica reaches the others at `WARDYN_PEER_URL` to serve a runner session another replica holds, using a peer key, and the replicas' clocks must agree to within 30 seconds. The chart sets it.
- Missing from the 0.11.0-rc.6 notes: an assistant start can carry `expected_previous`, and a start that no longer matches is refused with `409` `assistant_session_start_stale`.
- Correction to the 0.11.0-rc.6 notes: the removal of `WARDYN_MCP_LOCAL_SERVERS` and "MCP servers in their own sandbox" both shipped in 0.11.0-rc.5, not rc.6.

## [0.11.0-rc.6] — 2026-11-29

### Added

- Pause any run from `wardyn run pause` or the API. Where the runtime can freeze, pause freezes the agent in place and first writes the sandbox's files to disk. Where it cannot (Kubernetes runs kept on a drive, gVisor, Kata), or with `--stop`, pause asks the agent to exit so it saves its conversation, then stops it and keeps its files and drive; resume starts it again. Some runs cannot be paused, and the refusal says why (#2992).
- A stopped pause now ends the run's credentials from before it: after a stopped pause, the previous run token cannot request credentials or approvals (three reporting endpoints are exempt from that check) and is also revoked at the identity provider where the provider can revoke a single token, run-scoped leases end and ask again, and each credential the run minted gets a revoke row recording its outcome. Eligible GitHub installation tokens (those with a sealed copy) are queued to be handed back. Azure DevOps personal access token revocation can remain unfinished or be refused, and a refused token can still work until it expires. Resume waits for the local pause steps to finish. Migration `0442_run_pause_revoke` adds the tables that record it. A stopped pause asks the runtime to stop the run's MCP proxies and leaves its MCP servers running. If a proxy cannot stop, Wardyn logs a warning and the pause can still succeed.
- A stopped pause records the agent's conversation on the work drive. Supported agents (Claude Code `--resume`, Codex `resume`) resume their conversation, in the directory it was started in, when the work drive contains a verified conversation record.
- Container runs can ask for a GPU (`gpu`: `nvidia` through CDI, or `render` for `/dev/dri` render nodes), for people granted the new `gpu` feature. The run lands on this deployment's own Docker executor, a remote-hosted runner of its pool, when the operator sets `WARDYN_DOCKER_GPU`: CC1 runs only, never on a self-hosted or organization runner. Not yet tried on a GPU host. (#2958)
- MCP servers that start from a command can run in a sandbox of their own on Kubernetes server deployments whose NetworkPolicies are enforced.
- A unit update (`PUT /governance/units/{id}`) may name the `updated_at` it read as `expected_updated_at`; if the unit was saved or deleted since, nothing is written and the answer is `409` `governance_unit_stale`. A body without it is written as before. Unit changes drafted with the assistant always send it, so a rename can no longer put back a quota another administrator tightened after the draft read the unit.
- An optional mutual TLS check on the proxy-to-control-plane hop (`WARDYN_INTERNAL_MTLS`, off by default; needs the SPIRE identity provider and the Kubernetes runner); the run token is still checked on every request (#4074).
- The AI composer's run draft is now an editor: accept, discard or edit each proposed part, see the server's checks after every change, and send the draft on to New run's review.
- Assistant drafts: a run, template or unit save made from your own assistant draft is marked on its audit row, and a held unit change stores the session id; the mark changes no verdict, risk or approval count.
- Restrictions can combine over every user type a person's sign-in matches, not only the highest-priority one. Recorded only by default (`governance.restriction.alert`); applied with `WARDYN_IDENTITY_NARROWING=enforce` (#4073).
- A unit or group decider approving an egress host request needs the same `egress_host` grant on that host as the run's owner. By default this is recorded only (`approval.authority.alert`); `WARDYN_IDENTITY_NARROWING=enforce` refuses the approve. Other approval kinds are unchanged (#4073).
- Migration `0439_runner_walls` adds the `runner_walls` table: one narrow-only walls document per registered runner, for the runs placed on it (#3860). It is additive and changes no run until a runner's walls are saved.
- Walls for a runner: a runner's owner can deny sites, block desktop directions, keep credentials out, refuse pushes and raise recording for every run on it (#3860).
- A policy can hold a review push on an unattended run for an approver's decision with `push_rules.hold_unattended: hold`; an organisation or unit can refuse that in its ceiling (#3926).
- `sponsor_cap` on a service identity (`wardyn service-identity create|update --sponsor-cap`), off by default: each request is capped by what the same request would give the identity's sponsor (#4073).
- An MCP server that starts from a command now runs in a sandbox of its own. The run page lists each one with its state, Restart and Stop, and your organisation's Local MCP servers setting turns the feature on or off.

### Changed

- Reviving your own run with a stale or truncated group snapshot now meets the restrictions on your other user types as a new run does: refused under `WARDYN_IDENTITY_NARROWING=enforce`, recorded under audit, instead of quietly dropping them. An admin's revive is unchanged.
- A run on the server's own Kubernetes cluster that is lost in an outage is now kept, with its proxy stopped and no network, on a namespace whose network policy check passed, and its owner can revive it. Deleting such a run's proxy pod by hand no longer removes its agent (#4085).
- The automatic pause now writes the sandbox's files to disk before freezing (#2992).
- A governance limit set after a session opened now closes an open UI-app socket, noVNC or sign-in display, or inbound app socket within about a minute, and ends a desktop sign-in as an expired one ends; an open SSH connection made with a registered key still runs until it ends (#3943).
- The console says a change waits for approval, not for a second person, where a change may need more than one approval.
- An issuer portal reading the output of its person's run whose recording was erased, or could not be read in time or at all, now gets the same answer as for a run with no usable recording, not an empty capture gap, whether or not the server has finished settling that run's output, including output an earlier release settled. A portal is no longer served a capture gap that kept no bytes, or told that a finished run's output is still being captured: it gets the answer a run with no output gives. On a runner that does not capture output, a read that may not check the run's recording, or finds none, is told only that no command output is available, never that the recording has it. The SDK guide now says a run output read answers 200 only while output is kept, and 410 `run_output_expired` once the retention window or the in-memory tail's lifetime has passed.
- A decision the egress proxy retries is stored once if it arrives within 24 hours of the first time the control plane stored it, whether it came in a batch, as the single post a batch falls back to, or from the audit spool after a restart; a later delivery can still store a second row. This corrects the 0.11.0-rc.2 note that a retried batch adds no duplicate rows. The guarantee needs an upgraded control plane: one that does not read the new identity headers stores the decision as before, and a retry can add a row. Duplicate rows already stored stay. The upgrade builds one index on the audit table, and audit writes wait while it builds; see Operations.
- Known issue: a decision the control plane spools (the audit table was unavailable) is answered 202 and has its effects applied when it is spooled: the denial count, the run's idle and agent-activity clocks and the upstream fault hint. If that 202 is lost and the proxy retries directly before the spool drains, the retry is the decision's first database append and applies the same effects again, so one denial can count twice, the clocks can be refreshed again after their debounce, and an old fault hint can come back after the upstream recovered. Each of several spooled posts of one decision can do the same. A retry the database already holds applies none. Rows are still stored once. Tracked for 0.11.1: the spooled decision's effects will be applied once.

### Security

- The owner of a run kept on a Kubernetes runner after an outage can open it to copy work out only once Wardyn has seen the stop of that loss's proxy succeed; before, the door could open in the moment between the run being marked lost and its proxy being stopped.
- An admin's replay of another person's session recording is sent only once its `recording.read` audit row has been written or held by the local audit spool. When neither accepts it, or the server has no audit recorder, the replay answers `503` with `Retry-After` and sends none of the recording.
- With `WARDYN_START_AFTER_READBACK=on`, a run with extra containers is refused at create, and at dispatch when it was created before the setting: an extra container's command started with the sandbox and could change the shared work folder and drives before the proxy confirmed the run's policy.
- A run that would mount a person's drive writable is checked again just before its sandbox is made: when the drive's write access was turned off since launch, or cannot be read, the run fails instead of mounting the drive writable. Turning a team drive's `members_can_write` off used to leave a run launched before that with a writable mount.
- On Kubernetes, a CC2 or CC3 run's RuntimeClass is held at each create to the scheduling rule the runner applies at boot. A class made or changed after boot that let its pods onto any node, or onto the nodes other pods use, was admitted.
- A SCIM user search (`userName`, `externalId` or `emails.value`) under an identity provider that serves more than one tenant now returns only people of the configured tenant, as reading a user by id already did. It used to list another tenant's people, with their work email and active state.
- An issuer portal's token exchange now checks the person's suspension cutoff when console sign-in is not configured. A person suspended and then reactivated could otherwise exchange a provider token issued before the suspension. A server with no cutoff store to check refuses every issuer portal exchange.
- `GET /scim/status` under an identity provider that serves more than one tenant now lists only the configured tenant's failed group removals and drives to reclaim. It used to show another tenant's people there, and their rows could fill the list and hide this tenant's.
- An issuer portal exchange for a person suspended while the exchange was running is now refused and mints no grant. It used to return a grant to the portal.
- A server with no session cutoff store now answers an issuer portal grant with 503 `token_lookup_unavailable`, as it does when the cutoff cannot be read. It used to accept a grant minted on another server without checking the person's cutoff.
- A drive that was reclaimed after its person's purge no longer comes back on `GET /scim/status` once 200 newer reclaims are recorded.
- A runner whose record the server cannot read now loses its session 15 seconds after the last read that confirmed it, even while every read is failing, and a session still being admitted or resumed takes no work until its checks finish inside that time. Before, repeated failed checks kept the session open, so a runner revoked during a database outage could stay connected until reads came back. Runner sessions are now checked every 5 seconds, and a runner sent away this way reconnects with a fresh session once its record reads as claimed; it is not revoked.
- An assistant start now records that its run identity is owed a revoke before minting it, and is refused when that record cannot be written. The record is deleted once the run is stored. When the start stops before that, or its run is refused, the run watcher revokes the identity, retrying a failed revoke with a longer wait after each try until one succeeds, without delaying the watcher's other work by more than 5 seconds a tick. On split-role installs the migration grants `SELECT, INSERT, UPDATE, DELETE` on the new `pending_identity_revokes` table to every role granted `DELETE` on `run_attach_leases`, other than that table's owner.
- The assistant now rechecks the target and the run-history setting before it hands a session's records to its run, answers a finished turn only once its suggestion audit row is stored, and ends and cleans a session whose run ended even when nobody opens it again, counting retention from the run's end.
- Assistant runs now meet the organisation's agent rules and the person's limit on runs at once like any other run, a session whose template records name a template the person can no longer see asks for a fresh preview, a repeated end of the same turn counts once, and the cleanup no longer stalls on sessions another task holds.
- A run waiting in a pool's queue now counts toward the person's limit on runs at once when it is queued, an assistant start refused when its run is stored releases the run identity minted for it, an assistant turn's audit row names the message that turn answered, and a run event whose payload is null is refused.
- A user type can no longer be deleted while a runner pool's use policy or a pending change still names it, and a grant, assignment, pool use policy or held change that names a type checks that the type still exists in the same step as the write, so a type made later at the same id never gets them. An approval whose apply finishes after its change lapsed is now refused as expired and writes nothing, and a pending removal no longer keeps a type from being deleted.
- A portal's token exchange for a person whose user type was deleted, or deleted and made again at the same id, after the exchange chose it is now refused as an unknown type, and a live delegated token now keeps its user type from being deleted or made again, as an API token does. Migration `0436_user_type_incarnation` adds `user_types.incarnation` for this.
- With `WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY` set off, a `PUT` that would create a governance profile at an id a deleted profile left behind (a portal pin, a run, a membership, a pool use policy, a saved schedule or workload, a governance change and the like still name it) is refused with the same `404` as when creating by `PUT` is off, and so is the approval of a held create at such an id; a create at an id nothing names still works. A deleted profile's id is now recorded, and no profile is ever made at it again, so a saved schedule's request that names it never runs under a new one. Migration `0441_retired_governance_units` adds the table for this. A runner pool use policy write now checks that each profile it names still exists in the same step as the write.

### Fixed

- A drive fill whose destination folder cannot be read now stops before copying anything, and a fill whose destination, or any folder above it inside the drive, is a link is refused too.
- A runner that reconnects with Linux VM sandboxes turned off no longer stalls every other run on it when it still holds a running Linux VM. The VM is reported as there, with its agent state unknown, instead of failing the whole report.
- `wardyn support-bundle`: when it cannot read the Compose file, its note now tells you to rerun with the right `--compose-file <path>` and review the redacted bundle, instead of suggesting you attach the expanded Compose output by hand, which skips the redaction.
- A push held for review and approved late now says to retry the same push, and to send it once more if Git asks you to resend a large one; the timeout message for an unattended run reads as that instruction.
- Assistant drafts: a new unit saved from your own assistant draft, held for approval or applied directly by a unit admin, is now marked like an edited unit; before, only a save of an existing unit could be.
- When a credential finishes minting as the proxy stops, the proxy now tries to revoke it even if the request was refused because the control plane was unreachable. Revocation at shutdown is best effort.
- A push held for review that is too large to keep in memory gives its buffer back before its approval is asked for, so the run's inspection room is free while the control plane answers. An approval that comes straight back is answered by asking to push the same commits again.
- Wardyn checks the Mac's last accepted device certificate report at every placement. A report counts from the time Wardyn recorded it until just before it is 12 hours old. A time ahead of the server clock becomes current when that clock catches up. A Mac can also qualify again by sending a fresh report.
- The MDM device CRL is used only from its this-update time up to its next-update time, whether just fetched or read from the cache; a list that is not yet valid never replaces one still in force, and with none in force Macs are refused.
- A repeating schedule's start booked while its schedule was being deleted, or its owner's run tasks erased, no longer keeps its task text in the answer kept for a retry of the booking, in its extra containers' commands or in its Run again document. The run is held back from starting until that cleanup is done, and a later sweep finishes it, after a restart, after another cancel of the run, and with `WARDYN_SCHEDULED_RUNS` off. Migration `0434_agent_runs_tasks_erased_idx` adds an index on `agent_runs` for that sweep.
- The Audit page now words a kill row by what was recorded: "Killed" only for a kill that completed, "Stop pending" while the sandbox's stop awaits confirmation, "Cancelled" for a run that never started, "Kill failed" when part of the kill failed, and "Kill requested" on older rows with no recorded outcome.
- The Audit page keeps its rows in the feed's order: a day's rows are grouped only while they sit next to each other, so a Tuesday row after a Monday row no longer moves up under the earlier Tuesday heading.
- Preview URLs: when you sign in with the shared admin token, another person's previews no longer show an Open button that could only fail, and a failed Open now says the preview can't be opened and may have ended or not be open to you.
- Run output: when a run has no command output to show, the Output tab now says so plainly, shows the server's own sentence, and offers the link to the run's recording only when the server says there is one to open.
- A macOS app installed from a disk image no longer keeps an ACL from the image that lets another account write the installed app: both copies drop it and the staged app is stripped of any ACL, while /Applications keeps its own.
- A Linux VM run's agent session no longer holds up the next host when its host has stopped reading: closing a session signals Accept first, ends a write in flight, and bounds its final notice.
- The Linux VM network relay no longer treats a guest's new connection attempt on a reused source port as the retransmit of a refused one: a refusal is remembered by its connection's four values and the SYN's initial sequence number, for 10 seconds and up to 4,096 entries.
- A reclaim of a drive's storage now waits while any run that was live when this upgrade ran is still running, because nothing says what that run mounted. Migration `0433_drive_reclaim_unknown_holders` lists those runs by id when it runs, so the check does not depend on clock readings; run the upgrade with the old wardynd stopped. Once those runs end, reclaim works as before. In a split-role install the app role needs `SELECT` on `drive_reclaim_unknown_holders`; until it has it, every drive reclaim is refused.
- Operations: the guide's split-role conversion now keeps the app role read-only on the Windows licence lease and drive reclaim tables when it is run after an upgrade.
- The audit row for a run-history retention sweep is now written once per sweep, counting the runs it deleted (a change of leader can split one sweep's count across two rows), even when the audit log was unavailable or the server stopped right after the delete: the count is kept in the database and the row is written before the next sweep deletes anything, or when the server starts if the sweep is turned off. Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migration grants `SELECT, INSERT, UPDATE` on `run_retention_receipts` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner; if the app role is not one of them, grant it the same before turning the sweep on, or the sweep fails.
- When a change requires review, removing or loosening a restriction on branches, first use, hold time or hold count now sends it to a second person, even when a member's own policy allows more.
- AI composer: a field you change while your message is still being sent now goes with your next message; before, it could be left out of both.
- AI composer: a unit or template save no longer goes out after you end the conversation while the save is waiting; nothing is written and the draft says the conversation ended.
- AI composer on a phone: a proposed part you discarded no longer comes back when you close and reopen the draft; the assistant's next proposal offers it again.
- A runner now deletes a retired run's output only after the retirement is saved. While the save keeps failing, it keeps the output and tries again, and a reconnect or a reinstalled release hook no longer deletes the output early.
- `wardynd -recovery-inventory` no longer reports a Helm install from the Kubernetes sandbox runner, which the chart leaves off by default. It reports Helm only in the Helm chart's pod, which the chart now marks with `WARDYN_POD_MANAGED_BY`. Anywhere else, a Compose or managed desktop install included, it reports `unknown`, names the Helm, the Compose and the managed desktop place for each item, and says how to tell them apart.
- `wardynd -recovery-inventory`: the drives item's location and note now give one rule, one object per drive per resolved home, each person's own and a team drive's one shared home, named `wardyn-drive-<drive-id-hex>-<home>` (`wardyn-drive-<drive-slug>-<home>` on a drive on the older `slug` naming scheme), or `<host_root>/<home>` for a `host_path` drive, plus one per portal a team drive is allocated to, named `wardyn-portal-<drive id>-<home>`. Before, the location said one volume per person.
- `wardynd -recovery-manifest` names a staged portal folder by the volume or claim it lives in, `wardyn-portal-<drive id>-<home>`, instead of a `wardyn-drive-*` name its bytes never lived in. On a team drive that can hold portal folders, a home shaped like one that no portal allocation names gets `object_unknown` and no object; every other drive keeps its own object name, a `host_path` drive its `<host_root>/<home>`.
- `wardyn service-identity update` help and the API tokens guide now say that, with change review on, turning the sponsor cap off normally takes effect after all required approvals.
- Removing a platform's envelope no longer warns that every change below it will need approval again; the usual approval rules apply.
- Two terminal panes opened while a sandbox is still preparing no longer both start the assistant.
- AI composer on a phone: the draft bar counts the draft as it stands, after discards and edits, and a finished conversation's draft is no longer kept in the tab once you leave the composer.
- Moving a run (not yet available): the move archive now tells apart file or link names that differ only in bytes that are not valid UTF-8, and refuses extra data after its manifest.
- Live approvals: the More options menus are now unavailable when the row's own buttons are, and a stale check no longer replaces a newer status.
- With `WARDYN_AUDIT_RETENTION_AUTODROP` on, a failed write of `WARDYN_AUDIT_RETENTION_DAYS` no longer lets the sweeper drop audit partitions under the window stored before, which can be shorter. The sweeper leader writes the window at every daily sweep and drops only when that sweep's write lands.
- An approved MCP tool call is now sent to its server at most once, including where a retry is usually safe: a reused connection, a refused HTTP/2 stream or a GOAWAY. For a call with an operation key, Wardyn tries to record an answer once it receives the server's response headers. If the connection fails before then, or that record cannot be updated, the send stays marked unanswered. A response cut short after its headers can still be marked answered.

### Corrections to earlier notes

- Correction to an earlier release note on the Runs board's refresh. The board's cut is the newest end time among the runs it holds, less two minutes, not a fixed look-back from now. When it holds no ended run, so no cut can be made, it asks for the full page.
- Correction to an earlier release note on the Launched screen. A starting run's new state shows when an event arrives and the run is read again successfully. Without an event, a poll checks for a change every four seconds while polling is active, and a state change is shown once that read succeeds.
- Correction to an earlier release note on `run.sandbox.start`. A Kubernetes run writes the row only when at least one valid fact about where it runs is known: its node, RuntimeClass or handler. It names the node only when the node could be read, and a run with no valid fact writes no row.
- Correction to an earlier release note on setup status warnings for CC2 and CC3 RuntimeClasses. The warning that a class's nodes carry no taint it tolerates is given only when the runner read the cluster's nodes at startup. The warning that a RuntimeClass sets no scheduling is a separate check and does not need that read.
- Correction to an earlier release note on the sweep hand-off. For the runs, credentials and records families, the watchdog asks the replica that leads a family to give it up when every watched sweep of the family has stopped ticking. Another replica can take the family over once the previous replica's sweeps have stopped; a sweep that ignores cancellation keeps the lock until it ends. The audit family has no watched sweep, so the watchdog never asks for it to be given up.
- Correction to an earlier release note on a site's default pool. A run uses it only when it names no pool, nothing pins it to one runner, its homed drives are all at one site, and the default is an active pool the person may use; a site default that is not suitable is skipped. The person's default then applies, and the organisation's default is tried only when the person has none set. A saved default that is set but cannot be used refuses the run and is not skipped. A pool that is eligible but full does not fall through to another default, as the [Sites](docs/operations/sites.md#which-pool-a-run-goes-to) page says. The run and its audit row carry site fields only when the pool they go to has a live site.
- Correction to an earlier release note on disk drive conflicts on a Mac. A run is refused early only when a run that has not finished is recorded as holding the drive. When the hold could not be recorded, the Mac's own lock decides, as before.
- Correction to an earlier release note on the organisation sites migrations. They are `0414_org_sites` and `0415_run_site`. The note that an older server cannot read a run that a site's default pool placed is withdrawn. The separate instruction to stop every older replica before the first 0.11.0-rc.4 replica starts still applies, because 0.11.0-rc.4 introduced the sweep family locks and an older replica does not take part in them.
- Correction to an earlier release note on `watch` on pods. The pod watch, and the `watch` grant on pods in the runs Role of both Helm charts (`wardyn` and `wardyn-runnerd`), were already in 0.11.0-rc.3. A Role you write yourself still needs `watch` on its `pods` rule when you come from 0.11.0-rc.2 or earlier.
- Correction to an earlier release note on `wardyn audit verify`. A verifier that predates format 2 exits 1 on a new row whose full content it checks, because it ignores the row's format and salt. It can also exit 3 when events are withheld, and exit 0 when the export holds only checkpoints, so those results are not a check of a new row. The 0.11.0-rc.4 CLI can verify a complete salted row. Use it, or a later one, to verify a new export.
- Correction to an earlier release note on `git` and the run's certificate bundle (`GIT_SSL_CAINFO`). The exception for declared repositories holds only for those that already go through the broker. A declared HTTPS URL with no broker rewrite is cloned the regular way.
- Correction to the 0.11.0-rc.1 note on held logouts: a logout is held while this server is still getting ready to process logouts, and it is not applied yet. The provider must retry until it gets a success. This server holds at most 256 logouts in memory and a restart loses them, so the 503 now says so, and it no longer promises the logout will be applied. An overflow past 256 answers a different 503 text.
- Correction to the `wardyn run forward` refusal note: a server that supports forwarding with `WARDYN_ATTACH_FORWARD` off names `WARDYN_ATTACH_FORWARD`; an older server without the forwarding route names `WARDYN_SSH_LISTEN`.

### Removed

- `WARDYN_MCP_LOCAL_SERVERS` and the path that ran an MCP server inside the agent's sandbox. The switch is no longer read and logs one warning at boot if it is set.

### Before you upgrade

- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_schedules` to every role that was granted `UPDATE` on `run_queue`, other than that table's owner. If the app role
  is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES`
  step in Operations, grant it the same on the table as soon as the migration has run. Until then no schedule can be made,
  and a person's run tasks or credentials erasure fails until the grant is given.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_outage_terms` (`UPDATE` on its `proxy_pauses` column only, which migration `0424_run_outage_proxy_pauses` adds). They grant it to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the migration has run. Until then a run whose outage terms are not the default ones is refused at start, and a run on a connected runner cannot be leased: it does not start, or it stops when its current lease runs out. Without the `proxy_pauses` grant no run starts, revives or narrows its egress. They also grant `SELECT, INSERT, UPDATE, DELETE` on `run_github_token_seals` and `SELECT, INSERT` on `run_local_containment` to the same roles. Without the first a GitHub token mint fails for a run with a masking manifest, and a run's revoke records `broker_error` and writes no `credential.revoke` rows; without the second the runner's STATE page that reports a local containment is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, DELETE` on `identity_token_bindings` to every role that was granted `DELETE` on run_attach_leases, other than that table's owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then, without the `cp_heartbeat` grants the control-plane heartbeat fails with a warning and no server
  outage window is recorded. Without the `outage_windows` grants no outage window is recorded (each failure logs a
  warning), and a remote runner's fresh session is refused when the runner connects, since starting it ends the runner's
  link outage window; a session that resumes in its window with no actions pending skips that write and stays up. A
  server with no remote runners loses only the windows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0417_run_containers` grants `SELECT, INSERT, UPDATE, DELETE` on
  `run_containers` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no run
  starts, a revive that re-checks image admission fails, and a person's run_tasks erasure fails; give the grant, then
  run the erasure again.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `drive_reclaims`, and `SELECT, INSERT` on `drive_object_holds`, to every role that was granted `UPDATE` on the user
  drives table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up
  new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the
  migration has run. Until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on `inbound_federation` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT` on `inbound_trust_tokens` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0413_run_previews` grants `SELECT, INSERT, UPDATE, DELETE` on `run_previews` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_history_tombstones` to every role that was granted UPDATE on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the unit admins' audit view, the device audit ingest and erasing a person's recordings fail.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on
  `mac_disk_holds` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run that
  names a disk drive is refused at create and at Review, because the server cannot read the table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0416_machine_snapshots` grants `SELECT, INSERT` on `run_fork_sources`,
  `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts`, and
  `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, to every role that was granted `DELETE` on `run_attach_leases`,
  other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on each
  table as soon as the migration has run. The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover the three
  tables granted fewer verbs: the migrations take every other privilege on them away from every role but their owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `org_sites`, `org_site_pools` and `org_site_drives` to every role that was granted `UPDATE` on `runner_pools`, other than that table's owner. An install that granted by hand grants the new tables to the role that updates runner pools.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on
  `sweeper_families` to every role that was granted `UPDATE` on `sweeper_leader`, other than that table's owner. If the
  app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no
  replica leads the sweeps that run once.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_clone_status` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run's
  repository clone outcome is not recorded.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0426_run_moves` grants `SELECT, INSERT, UPDATE` on
  `run_moves`, `SELECT, INSERT` on `run_placements`, and `SELECT, INSERT, DELETE` on `run_sandbox_specs`, to every role
  that was granted `DELETE` on the attach leases table (run_attach_leases), other than that table's owner. If the app
  role is not one of those roles or a member of one, grant it the same on each table as soon as the migration has run.
  The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover these three tables: the migration takes every other
  privilege on them away from every role but their owner. Until the app role is granted `DELETE` on
  `run_sandbox_specs`, a terminal run's sealed spec is not deleted; its proxy config still is.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT` on `windows_licence_leases`, and
  `SELECT, INSERT, UPDATE, DELETE` on `windows_licence_pools`, `windows_licence_holders` and `windows_images`, to every role that
  was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, grant it the same on each table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in
  Operations no longer covers the leases, since the migration takes back every other grant on them. Seats are taken and
  freed only by the migrations' triggers, which run as the table owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_mcp_sandboxes` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run with
  an MCP server that starts from a command does not start.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `runner_walls` to every role that was granted `UPDATE` on `runners`, other than that table's owner. If the app role is
  not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step
  in Operations, grant it the same on the table as soon as the migration has run. Until then saving or reading a
  runner's walls fails.
- Upgrade note: if sign-in requires a verified email (`WARDYN_OIDC_REQUIRE_EMAIL_VERIFIED`) or limits sign-in to listed email domains, a service identity with `sponsor_cap` whose sponsor has no fresh record of the verified email is refused with `service_sponsor_unresolved` (cause `sign_in_refused`) until the sponsor signs in again. Each such sponsor must sign in once after the upgrade, because earlier sign-ins kept no record, and a sign-in recorded by an older replica during a rollback lapses it too.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0432_run_retention_receipts` grants `SELECT, INSERT, UPDATE` on `run_retention_receipts` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the run-history retention sweep deletes no runs, because each batch it deletes records its count in that table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0433_drive_reclaim_unknown_holders` grants `SELECT` on `drive_reclaim_unknown_holders` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every drive reclaim is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0444_pending_identity_revokes` grants `SELECT, INSERT, UPDATE, DELETE` on `pending_identity_revokes` to every role that was granted `DELETE` on `run_attach_leases`, other than its owner. If the app role is not one of those roles or a member of one, grant it the same on the table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in Operations does not cover it, since the migration takes back every other grant on it. Until then every assistant start is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0443_runner_session_holders` grants `SELECT, INSERT, UPDATE, DELETE` on
  `runner_session_holders`, `runner_peer_replicas` and `run_output_repair_audits` to every role that was granted `UPDATE`
  on `runner_inventories`, other than that table's owner. If the app role is not one of those roles or a member of one,
  and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the
  three tables as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0442_run_pause_revoke` grants `SELECT, INSERT, UPDATE` on `run_pause_revokes`, `run_pause_revoked_jtis` and `run_pause_owed_events` to every role that was granted `UPDATE` on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the three tables as soon as the migration has run. Until then the stopped-pause credential checks, which read and write these tables, fail with a permission error.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0441_retired_governance_units` grants `SELECT, INSERT` on `retired_governance_units` to every role that was granted `DELETE` on the governance profiles table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no governance profile can be created or deleted.
- `WARDYN_MCP_LOCAL_SERVERS` is removed. An MCP server that starts from a command now runs only in a sandbox of
  its own, with `WARDYN_MCP_OWN_SANDBOX` on and your organisation's Local MCP servers setting On. Its sandbox gets
  none of the run's files, so add the hosts it needs, including the package registry for an `npx` server. End any
  run that uses one before you upgrade: a revive afterwards does not restart it.
- Migration `0435` builds an index on `audit_events` with a plain `CREATE INDEX`, and audit writes wait while it builds. `audit_events` is partitioned, so the index cannot be built `CONCURRENTLY` ahead of the upgrade. On a large audit history, upgrade in a maintenance window with `WARDYN_MIGRATE_TIMEOUT` (five minutes by default) raised above the time every pending migration takes together (one bound covers them all), or boot fails closed when they outlast it.

## [0.11.0-rc.5] — 2026-11-27

### Added

- Repeating scheduled runs (daily, weekdays, weekly) and a Schedules screen, behind `WARDYN_SCHEDULED_RUNS` (#3458). A person's `run_tasks` or `credentials` erasure, and a leaver purge, delete their schedules.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_schedules` to every role that was granted `UPDATE` on `run_queue`, other than that table's owner. If the app role
  is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES`
  step in Operations, grant it the same on the table as soon as the migration has run. Until then no schedule can be made,
  and a person's run tasks or credentials erasure fails until the grant is given.
- A policy can shorten, and an admin can lengthen up to 24 hours, how long a run's network keeps serving while Wardyn cannot be reached, and a policy can mark it strict or end unattended runs after an outage (#4082).
- Sandbox browser lockdown (#2970): with `WARDYN_BROWSER_LOCKDOWN=on`, every container and Linux VM run gets a Chromium
  policy the agent cannot change, allowing only the extensions you list. `wardyn-signin browser` refuses debugging and
  extension flags, and `wardyn-signin cdp --agent --session` drives a page without a debugging port.
- The run's policy view, its Policy tab and `wardyn run policy` show each host-scoped secret that went in as its value, and why (#3741).
- The run page shows a repository clone that was skipped or failed; images from this release report it (#3159).
- A policy knob, `local_folders`, walls off folders from a person's computer (#2990). `deny_remote` keeps them off a run on another machine, `deny_pull` keeps the sandbox's changes from coming back, `max_push_mib` and `max_pull_mib` cap one sync session or pass, and `deny` adds ignore patterns. The boundary, a unit or a run's policy can set them; each refusal names the layer that set its wall.
- `wardyn sync --git` of a repository with SHA-256 history makes a SHA-256 repository in the sandbox. A sandbox git older than 2.29 is refused with a sentence saying it cannot hold SHA-256 history.
- Inbound federation (#3787): a machine swaps a token from its organization's own identity provider, such as a CI job's, for a short-lived inbound token of one service identity at `POST /api/v1/inbound/exchange`, with no Wardyn credential. See [Inbound federation](docs/operations/inbound-federation.md).
- It is off until a signed-in admin or security admin turns it on (`PUT /api/v1/inbound-federation`). The same people add a trust for one exact issuer, audience and subject (`/api/v1/inbound-trusts`); an API token cannot do either. Under `WARDYN_GOVERNANCE_SECOND_HUMAN` both are held for a second signed-in admin, and turning it off cancels a pending turn-on.
- A trust's audience must be the origin of `WARDYN_OIDC_REDIRECT_URL` or `WARDYN_RUNNER_ORG_URL`, with the base path when one is set; the UI-sandbox address is never one. A swapped token lasts 15 minutes by default, an hour at most, and never past the provider token's own expiry.
- The identity's sponsor sees and removes its trusts, and a sponsor change or a retire removes them. A revoke of all the sponsor's sessions, or of everyone's, stops the sponsor's trusts until the sponsor confirms each one again.
- Migration `0409_inbound_federation` creates `inbound_federation` (one row, off), `inbound_trusts` and `inbound_trust_tokens`.
- Custom components can carry request rules (`request_rules`): rules on method and path that allow, hold for a person, or refuse what a run sends to the component's own hosts, on the run's own requests and on the MCP broker's. They only narrow what the run's policy allows. They are off until an admin turns on `features.component_request_rules.enabled` in site config. Once on, the organisation's component editor and a person's own component dialog both add, change and remove them; while off, each offers only to remove stored rules.
- Preview URLs in the console. The run page has a Preview URLs tile where the run's creator creates a preview of a port (private, or Organisation where the ceiling allows), opens it in its own tab, copies an Organisation preview's link and revokes it; a security admin sees the tile to list and revoke, and a background run's tile says it has no web application gateway. An Organisation link is the console route `/previews/<run-id>/<port>`, which mints the ticket and enters in the same tab. Settings has a Preview URLs card for the switch and the ceiling, and the cockpit's layout gains the tile.
- A Linux VM run can open in a native window on the computer its runner is on (`wardyn window <run>`), with no clipboard. While the window is open the run's browser desktop only watches, and a pause closes the window. Off until `features.local_window.enabled` is on ([Linux VM sandboxes](docs/operations/linux-vm-sandboxes.md#a-window-on-your-own-computer)).
- A Linux VM run's Desktop tile on the run page has a "Window on your computer" section while `features.local_window` is on: the `wardyn window <run>` command to copy, or the sentence the window would be refused with; while a window is open, since when and on which runner, and that the browser desktop only watches.
- A run whose token expired while Wardyn could not be reached gets its network back by itself once Wardyn checks the run again (#4082). Past its outage allowance a run's network pauses, or the run ends when its policy is strict, and a strict run lost to an outage past its allowance cannot be revived. A token that expired more than 24 hours ago is not recovered, and a run already lost to an outage comes back only by revive.
- GitHub installation tokens a run minted are handed back to GitHub after the run's revoke, by a background worker that retries a failed hand-back until the token expires; the revoke does not wait for GitHub (#4083).
- `wardyn-runnerd contain --run <id>` or `--all` stops a run's proxy on its runner host and drops its later leases while the organisation cannot be reached; the organisation records it from the runner's next STATE page and refuses the run's revive (#4083).
- Machine kinds at a site: a `machine_kind_denials` entry can name a `site_id`, so a super admin can deny a machine kind on runners of one trust class at one site and allow it at another. The entry holds only on runners whose pool is at that site, and only while sites are on; the refusal names the site.
- `WARDYN_IDENTITY_NARROWING` (`audit` by default) records, and under `enforce` applies, two narrowings by the identities behind a request (#4073).
- Windows VM sandboxes (`machine_kind: "windows_vm"`, `windows_image`): a desktop-only Windows guest on an organization runner, started from an image your organisation registers, with one seat of a licence pool per running VM. Admins manage pools, holders and images under `/windows-licence-pools` and `/windows-images` ([Windows VM sandboxes](docs/operations/windows-vm-sandboxes.md)). Windows VM sandboxes have not yet been tried with a real Windows image on a real host. The checks that run on every backend change cover the VM's settings, the licence pool's limits, the network path and the start of the VM's firmware. They do not boot Windows. A Windows VM run needs recording off in the policy that launches it: on an install that keeps recordings and sets no level, a plain launch is refused until that policy says off.
- Kubernetes: `k8s.runService.enabled` (`WARDYN_K8S_RUN_SERVICE`, default on) turns off each server run's own Service and EndpointSlice. Off, the agent pod starts once its proxy pod is Ready and reaches that pod's IP, as in 0.11.0-rc.3, and the runs Role needs no `services` or `endpointslices` verbs. `WARDYN_K8S_AGENT_SANDBOX_KEEP` needs it on and refuses to boot without it. The chart's value wins over an `env` or `extraEnv` entry of the same name.
- Helm: `k8s.admissionPolicies.create` decides whether the chart renders the two run Service admission policies and their bindings. Unset, it follows `k8s.rbac.create`. They render only with `k8s.runService.enabled`, and the chart checks for Kubernetes 1.30 and the admission API whenever it renders the run Service policies or the agent-sandbox pod policies. A value that is not `true`, `false` or null stops the render, for this key and, with `k8s.enabled`, for `k8s.runService.enabled`, where null keeps the Service on. When the Service is on and the chart renders no policies, its install notes name the policies the platform team must apply.

### Changed

- `wardyn-signin browser` takes only `--headless` and start URLs, and starts Chromium with a fixed environment.
- A service identity's cap of 20 live tokens no longer counts the tokens exchanged under its trusts. Each trust has its own `max_live`.
- The `service_identity.update` and `service_identity.retire` audit rows carry `trusts_removed`.
- A browser desktop that has control now also gives way to a window onto a Linux VM run on the person's own computer, and is view only while one is open, as it is for a window on the Mac. Its close code stays `4006`, with the shorter reason "A window is open on the person's computer, so this desktop only watches. Open it again from the run page to watch it.", which fits a WebSocket close frame. On that close the browser viewer's title names the kind: "A window onto this Linux VM is open on the person's computer" on a Linux VM, and the Mac's title is unchanged.

### Security

- A Linux VM guest now refuses a managed file whose directory the agent could replace, as the Docker runner already did.

### Fixed

- The drive backup and restore steps in Operations now keep each drive's ownership label. Backup records every label
  beside each volume or claim it backs up for the restore, and restore puts them back as recorded. Before, the guide said to leave the label off,
  and a restored drive could then be mounted for another person who resolves to the same drive and home.
- The Compose backup and restore in Operations now run as scripts that stop at the first failed command, and pause
  for the steps only you can do. Each backup writes into a new directory of its own, and you mark it complete only
  once it has finished. The restore reads one complete directory, so a retry cannot pair new files with an earlier
  owner's labels. The recording store is chosen once at backup and kept with it. The drive backup lists every
  `wardyn-drive-*` volume, and every `wardyn-portal-*` volume a portal keeps on a team drive, and stops if it cannot.
  Before copying one it checks which installation owns it: a volume whose drive label is one of this installation's
  drives is backed up with its labels, and every other one, or every one where two installations run from copies of
  one database, is asked about first. A volume confirmed as this installation's is backed up, and marked unresolved
  until its owner is worked out unless its labels hold exactly one of this installation's drive ids, one home and the managed marker. Another installation's is left out, and a deleted drive's
  is archived apart for you to keep or discard, outside the restore. The restore works from that list and stops on any missing archive. With only this restore creating, removing or replacing drive volumes on the Docker daemon until it finishes (no Wardyn server, other restore or manual recovery), it creates each
  volume new, and checks the volume's labels and that it is empty before writing any file. It stops before starting
  the stack on a missing label record or a drive the restored database does not hold. A backup with no label
  record is untarred to a plain directory, never straight into a managed volume, and a group or portal folder is
  restored through its own allocation.
- Before copying from or deleting an old Kubernetes drive claim by hand, the guide now has you stop the person's runs.
  It has you check the claim's labels and that no pod names it. The delete is conditional on the claim's recorded UID
  and version, so a replaced claim is refused instead of deleted. Removing a departed person's claim or volume by hand
  now also checks its subject label against that person's digest, since two people can resolve to one home.
- The Kubernetes drive guide in Operations no longer tells you that renaming any drive leaves its claims behind. A drive registered from migration `0067` onward names its claims by its id, so a rename leaves its claims in use as they were. Before reclaiming a claim, the guide now has you work out the claim each current home resolves to. Before, following it could delete a claim still in use.
- `wardyn sync --git` and `--pull-commits` across a SHA-1 and a SHA-256 repository stop before any fetch with a message naming both hashes, where git used to report a corrupted pack and could leave a partial pack behind; no laptop ref is written.
- `wardyn run --wait` and `wardyn run get` now show a failed run's reason even when more than a page of refused output reads come before it in the audit trail. The CLI reads up to 100 pages of failure rows (100,000 rows) and then stops.
- Saving a policy with two copies of an approval-gated api_key grant is refused when only one copy was already stored; each stored grant now covers one submitted copy.
- Correction to the 0.10.0 notes: on Docker Engine 28 or later, Wardyn requests an isolated run network with IPv6 off, then checks the network after creation and again on restart or proxy replacement. By default an incompatible network is refused. With `WARDYN_ALLOW_HOST_REACHABLE_RUN_NETWORK` on, Wardyn warns and can use it, so the setting is not without effect on those engines. It is off by default.
- On an Azure DevOps organisation engine, a Git request waiting behind another request for the same credential now counts that wait, and its own mint, against its nine-minute hold budget instead of the approval timeout alone.

### Before you upgrade

- Raising the site's outage allowance, or a policy that shortens the outage allowance or sets `strict`, makes runs fail at start on a run proxy older than this release. An operator who pins the proxy image upgrades it first.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_outage_terms` (`UPDATE` on its `proxy_pauses` column only, which migration `0424_run_outage_proxy_pauses` adds). They grant it to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same as soon as the migration has run. Until then a run whose outage terms are not the default ones is refused at start, and a run on a connected runner cannot be leased: it does not start, or it stops when its current lease runs out. Without the `proxy_pauses` grant no run starts, revives or narrows its egress. They also grant `SELECT, INSERT, UPDATE, DELETE` on `run_github_token_seals` and `SELECT, INSERT` on `run_local_containment` to the same roles. Without the first a GitHub token mint fails for a run with a masking manifest, and a run's revoke records `broker_error` and writes no `credential.revoke` rows; without the second the runner's STATE page that reports a local containment is refused.
- A connected runner older than this release is refused a run whose outage allowance is not the default one or whose outage terms are strict; upgrade the runner first. Every other run still starts on it, one that only ends unattended runs after an outage included.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, DELETE` on `identity_token_bindings` to every role that was granted `DELETE` on run_attach_leases, other than that table's owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then the server records no outage window and logs a warning, and refuses every remote runner's session when
  the runner connects; a server with no remote runners loses only the windows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0417_run_containers` grants `SELECT, INSERT, UPDATE, DELETE` on
  `run_containers` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no run
  starts, a revive that re-checks image admission fails, and a person's run_tasks erasure fails; give the grant, then
  run the erasure again.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `drive_reclaims`, and `SELECT, INSERT` on `drive_object_holds`, to every role that was granted `UPDATE` on the user
  drives table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up
  new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the
  migration has run. Until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on `inbound_federation` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT` on `inbound_trust_tokens` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0413_run_previews` grants `SELECT, INSERT, UPDATE, DELETE` on `run_previews` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_history_tombstones` to every role that was granted UPDATE on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the unit admins' audit view, the device audit ingest and erasing a person's recordings fail.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on
  `mac_disk_holds` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run that
  names a disk drive is refused at create and at Review, because the server cannot read the table.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0416_machine_snapshots` grants `SELECT, INSERT` on `run_fork_sources`,
  `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts`, and
  `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, to every role that was granted `DELETE` on `run_attach_leases`,
  other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on each
  table as soon as the migration has run. The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover the three
  tables granted fewer verbs: the migrations take every other privilege on them away from every role but their owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `org_sites`, `org_site_pools` and `org_site_drives` to every role that was granted `UPDATE` on `runner_pools`, other than that table's owner. An install that granted by hand grants the new tables to the role that updates runner pools.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on
  `sweeper_families` to every role that was granted `UPDATE` on `sweeper_leader`, other than that table's owner. If the
  app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no
  replica leads the sweeps that run once.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `run_clone_status` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run's
  repository clone outcome is not recorded.
- Set `local_folders` walls only once every control-plane replica runs this release: an older replica serves a run's folders without them.
- Inbound federation, which lets machines call sandbox ports with tokens from your own identity provider, is new and off. Nothing changes until an administrator turns it on, except that split-role installs must apply the new grants before upgrading.
- Stop every wardynd older than this release first. An older server counts exchanged tokens against a service identity's cap, and leaves an identity's trusts in place when its sponsor changes or it is retired.
- Request rules on custom components (`request_rules`) are new and off by default. Turn them on with `features.component_request_rules.enabled` in site config. While it is off, a component that carries rules is refused rather than attached without them. HTTPS to a host that carries rules goes through port 443 only. The Azure DevOps and GitHub request checks behave exactly as before. Before going back to an older version, remove request rules from your components: an older version ignores them and attaches the component without them.
- Preview URLs for a run's ports are new and off by default. Turn them on with `features.preview_urls.enabled` in site config. `features.preview_urls.max_visibility` (`private`, the default, or `org`) is the widest any preview may be. Organisation previews need per-run hosts (`WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE`). Viewing a preview does not keep its run awake or wake a paused run; work the run does to answer it counts as the run's own activity.
- Opening a Linux VM run in a window on your own computer (`wardyn window <run>`) is new and off by default. Turn it on with `features.local_window.enabled` in site config; a runner that is already connected picks the change up when it next connects. Update the runner on that computer and the `wardyn` CLI to 0.11.0 first: an older runner cannot open the window. The window needs a Linux computer.
- Run proxies older than this release cannot pause or recover: an operator who pins the proxy image keeps today's one-hour outage limit for those runs. A runner agent older than this release also stops a pausing proxy at that limit: upgrade runner agents with the server.
- Moving a paused run to another machine is new and cannot be switched on yet: site config refuses `features.run_move` until a later release candidate.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0426_run_moves` grants `SELECT, INSERT, UPDATE` on
  `run_moves`, `SELECT, INSERT` on `run_placements`, and `SELECT, INSERT, DELETE` on `run_sandbox_specs`, to every role
  that was granted `DELETE` on the attach leases table (run_attach_leases), other than that table's owner. If the app
  role is not one of those roles or a member of one, grant it the same on each table as soon as the migration has run.
  The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover these three tables: the migration takes every other
  privilege on them away from every role but their owner. Until the app role is granted `DELETE` on
  `run_sandbox_specs`, a terminal run's sealed spec is not deleted; its proxy config still is.
- Windows VM sandboxes are off until an admin sets `features.windows_vm.enabled` in the site config and a runner's operator sets `WARDYN_RUNNER_WINDOWS_VM=1`. Wardyn does not supply, download or activate Windows: your organisation registers its own image and is responsible for its licences. Migrations `0427_windows_licences` and `0428_windows_vm_kind` add the tables `windows_licence_pools`, `windows_licence_holders`, `windows_images` and `windows_licence_leases`, three triggers on `agent_runs`, and `windows_vm` to `agent_runs.machine_kind`; split-role installs grant the app role the new tables (read only on `windows_licence_leases`). Stop every wardynd older than 0.11 first: an older server cannot read a `windows_vm` run. Runners that offer Windows VMs need the 0.11 QEMU image. Windows VM sandboxes have not yet been tried with a real Windows image on a real host.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT` on `windows_licence_leases`, and
  `SELECT, INSERT, UPDATE, DELETE` on `windows_licence_pools`, `windows_licence_holders` and `windows_images`, to every role that
  was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, grant it the same on each table as soon as the migration has run: the `ALTER DEFAULT PRIVILEGES` step in
  Operations no longer covers the leases, since the migration takes back every other grant on them. Seats are taken and
  freed only by the migrations' triggers, which run as the table owner.
- An existing 0.11.0-rc.4 install with `k8s.rbac.create=false` whose chart rendered the two run Service admission policies: set `k8s.admissionPolicies.create=true` before its first upgrade to this release to keep them. Unset, the value now follows `k8s.rbac.create`, so an unchanged values file drops all four objects while the Role keeps its Service verbs. The alternatives are the platform team's own copies under their own names, or a finished drain with the run Service off, both below.
- `k8s.rbac.create=false` installs can keep the 0.11.0-rc.3 path by setting `k8s.runService.enabled=false` (`WARDYN_K8S_RUN_SERVICE=off`). The runs Role then needs no `services` or `endpointslices` verbs, and no Service or EndpointSlice admission policies are needed. With the agent-sandbox backend off too, the install needs no admission policy of either kind. `watch` on `pods` was already in rc.3's Role and stays optional here: without it the pod waits poll.
  - For a fresh install, or an rc.3 install that never used per-run Services, you can switch them off directly. If you used agent-sandbox keep on rc.3, follow the drain steps for any runs that used a Service.
  - The drain steps, for an install already running with the Service on (0.11.0-rc.4): end or stop the runs that use a Service, account for kept runs, and let their cleanup finish while the Role still grants the Service verbs. Only then switch it off and remove the verbs. A run's Service has no owner reference, and teardown deletes it. Switching off or removing the verbs first leaves those Services and EndpointSlices behind, and deleting them early can cut off running or kept runs.
  - A platform team that takes over the policies while the Service stays on applies its own copies under its own names first. On an existing release, the upgrade that sets `k8s.admissionPolicies.create=false` makes Helm delete the chart's two policies and two bindings, and an object applied under the same name is deleted with them.
    1. Apply two ValidatingAdmissionPolicies and two bindings named unlike the chart's. Each binding's `policyName` names its own policy, with the chart's runs-namespace selector and its match on wardynd's ServiceAccount.
    2. Confirm both bindings enforce `Deny`.
    3. Only then upgrade with `k8s.admissionPolicies.create=false`. The chart's own names suit only a fresh install that never rendered them.

### Known issues

- A drive fill into a folder Wardyn cannot list, for example one that allows entering but not listing, or a read that fails for a moment, can copy into that folder even when it already holds files, and can overwrite a file of the same name. Until this is fixed in a later candidate, fill only a new, empty folder that the run can read (`into`), and do not fill an existing drive whose contents you are not sure of.
- Moving a paused run to another machine stays off in this release, which cannot turn it on. The archive a move carries does not yet tell apart two file names, or two link targets, that differ only in bytes that are not valid UTF-8, and it accepts extra data after its manifest. Both are fixed before moves can be turned on.

## [0.11.0-rc.4] — 2026-11-26

### Added

- An experimental `spire` identity provider (`WARDYN_IDENTITY=spire`, off by default, Kubernetes only): each run token is a SPIRE JWT-SVID, its delegation chain is kept in the new `identity_token_bindings` table, and wardynd registers one SPIRE entry per run that selects only the run's proxy pod. Not yet run against a live SPIRE server. The chart's `spire` block wires it; see docs/operations/spire.md.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, DELETE` on `identity_token_bindings` to every role that was granted `DELETE` on run_attach_leases, other than that table's owner.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then the server records no outage window and logs a warning, and refuses every remote runner's session when
  the runner connects; a server with no remote runners loses only the windows.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0417_run_containers` grants `SELECT, INSERT, UPDATE, DELETE` on
  `run_containers` to every role that was granted `UPDATE` on `agent_runs`, other than that table's owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no run
  starts, a revive that re-checks image admission fails, and a person's run_tasks erasure fails; give the grant, then
  run the erasure again.
- Erasing a person's credentials also deletes the `identity_token_bindings` rows that name them, on every install, whichever identity provider is selected. A split-role install therefore needs the `DELETE` grant above even with the `embedded` provider, or the credentials erasure step fails.
- A custom component can name the image a run must use. A run on another image is refused with a sentence naming the component and both images (#1972).
- A run can carry up to 4 extra containers beside the agent (`containers` on `POST /runs`), on Kubernetes: each shares the agent's network, work folder and drives, egresses only through the run's proxy, runs under the agent's restricted security context with no secret, and takes its CPU and memory out of the run's size. Each image is pinned by digest and gated like `image`.
- With the image builder on, the server removes a reusable custom-image wrap (`wardyn-byoi/reuse:<key>`) once it is more than a week old and no run has been started on it for a week. It checks at start and every six hours, keeps an image a live run, a kept sandbox, a workspace or a starting run uses, and leaves images no run in its database recorded. Each pass that removes one writes an `image.reuse.reclaim` audit row.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on
  `drive_reclaims`, and `SELECT, INSERT` on `drive_object_holds`, to every role that was granted `UPDATE` on the user
  drives table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up
  new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the
  migration has run. Until then a drive reclaim is refused, and so is a run that names a Docker volume or claim drive.
- `GET /runs` takes `ended_after` (RFC 3339): the ended runs listed are only those whose end time is after it, every live run is still listed, and the answer carries `X-Wardyn-Ended-After`.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on `inbound_federation` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT` on `inbound_trust_tokens` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `inbound_trusts` to every role
  that was granted `UPDATE` on `api_tokens`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0413_run_previews` grants `SELECT, INSERT, UPDATE, DELETE` on `run_previews` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- `wardyn run ssh`, `run exec`, `run forward`, `run editor` and `wardyn sync` connect with no registered SSH key when the operator turns on `WARDYN_SSH_TICKETS`: each connection takes a 30-second single-use ticket, never written to the command line, a URL or a file. `--key` keeps the registered key (#3280).
- A runner and the organisation now agree a larger per-stream window on the runner link (4 MiB instead of 256 KiB), so a long-distance link relays faster; each side holds at most 16 MiB (four streams' worth) of unread data per runner, up from 4 MiB. An older runner or organisation keeps the old window (#4070).
- `WARDYN_RUN_HISTORY_RETENTION_DAYS` (default `0`, keep forever) deletes runs that ended more than N days ago (at least 30), with their approvals and model usage; audit rows stay, and runs that held push or MCP evidence are kept. Runs dispatched to an enrolled runner since 0.9.3 are kept too (their output watermark holds them), so on an install whose runs go to runners it deletes only server-local runs. Each sweep that deleted anything writes a `run.retention.sweep` audit row (#4068).
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `run_history_tombstones` to every role that was granted UPDATE on the runs table, other than its owner. If the app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then the unit admins' audit view, the device audit ingest and erasing a person's recordings fail.
- A run on Kubernetes writes a `run.sandbox.start` audit row when its sandbox is created, naming the node it was scheduled on and the RuntimeClass and handler it runs under. It is written before the policy readback, so a start that then fails still says where it ran. A runner older than this release writes no such row.
- Setup status warns when a CC2 or CC3 RuntimeClass's nodes carry no taint it tolerates, so other pods can land on them. It also warns when the RuntimeClass sets no scheduling: its sandboxes can then run on any node with the runtime.
- People can make a team drive of their own, shared with their governance unit and the units below it, read-only for others until a super admin allows writing (`storage.user_drive.member_create.team_drives`, off by default; Docker only) (#3459).
- A person can fill their own drive from a GitHub repository of one of their workspaces with `POST /api/v1/me/drives/{id}/seed`. The fill is their own exec run, clones with their own GitHub token (the workspace's required integrations apply as for any run of it), and is audited (`drive.seed`) (#1110).
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on
  `mac_disk_holds` to every role that was granted `UPDATE` on the user drives table, other than its owner. If the app
  role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then a run that
  names a disk drive is refused at create and at Review, because the server cannot read the table.
- Sites: an admin names a place, such as an office or a cloud region, puts organization runner pools and admin drives at it, and picks one of its pools as its default. A run that names no pool and whose homed drives are all at one site goes to that site's default pool, ahead of the person's and the organization's defaults; the run and its `run.create` audit row name the site. Routes `/org-sites`, `/runner-pools/{id}/site` and `/drives/{id}/site`; see [Sites](docs/operations/sites.md).

### Changed

- On Kubernetes, Wardyn now learns that a pod it is waiting on has changed by watching its pods, instead of reading each waiting pod every 200 ms (every second for a running task). Many runs starting or stopping at once make far fewer requests to the cluster. Every decision still comes from reading the pod itself. The runs Role in both Helm charts (`wardyn` and `wardyn-runnerd`) gains `watch` on pods.
- On the server's Kubernetes cluster a run's agent pod is now created together with its proxy pod, not after the proxy is ready, so the two image pulls overlap. Each run reaches its proxy through its own ClusterIP Service with no selector, which Wardyn deletes with the run. The first command still waits for the proxy to be ready. Kubernetes runners (`wardyn-runnerd`) start as before.
- The Launched screen shows a starting run's new state as soon as it changes, instead of at the next 4-second refresh. It follows the run's event stream while the run starts or waits, and keeps the refresh as a fallback.
- A super admin's drive reclaim now keeps that person's drive storage from being attached until the storage confirms it is gone: a reclaim that times out or fails after asking the storage leaves the drive refused to runs (`409` `reclaiming`) until a later reclaim answers `deleted` or `already_absent`, and a reclaim is refused while any run that has not ended was started with that storage, whoever started it (#4137).
- An open run page reads only its newest audit rows on each refresh, and reads its recording lists again only when a new recording row appears. Each audit read for one run skips the months of the audit log from before the run was created.
- Between its once-a-minute full read, the Runs board reads only the live runs and the runs that ended in the last few minutes, and keeps the older ended runs it already shows. A change to a run that ended earlier, such as a new title, shows within a minute.
- With the SSH gateway off, `wardyn run forward` asks for a forward ticket for each connection, so it no longer counts against the run's terminal sessions.
- With `WARDYN_START_AFTER_READBACK=on`, an interactive run with a task is no longer refused. Its starting prompt or startup command waits in the sandbox until the run's proxy confirms its policy, then starts, so an application can be served with the setting on. This needs a Wardyn agent image from 0.11.0 or later; with an older image the run fails with its sandbox stopped and a hint to rebuild it. An interactive VM run with a task is still refused.
- Kubernetes: the fit warning and the start-time limit now judge a barrier run's agent pod with its RuntimeClass's scheduling and overhead.
- Audit rows are now hashed with a per-row salt that Postgres makes and stores with the row (hash format 2), so a row exported with its fields projected away can no longer be matched against a list of guessed values. Rows from before keep their format and verify as they did. A device sends its rows' format and salt, and the organisation re-checks the claim with them.
- Every audit row written under a run's token now names the run's owner and workload as `run_owner` and `run_workload`, and a service-owned run's sponsor as `sponsor`, taken from the verified token. A successful credential mint row carries only `run_workload`, because it is written without the audit sealer (a denied or failed mint goes through the recorders and carries the same keys as the run's other rows); a decision a runner spooled takes them from the stored run.
- A server egress proxy that cannot reach the control plane now keeps up to 50,000 decisions (32 MiB) in its container's temporary directory and sends them when it can, with their own times, instead of dropping them.
- A person's drive whose delete did not finish on Docker or Kubernetes is now retried by the server and shown to its owner as Deleting, instead of disappearing from their list until a super admin deleted it. A Mac disk whose delete waits for its Mac shows as Deleting too (#4061).
- A run that asks for a disk drive another run still holds is refused at create and at Review, instead of waiting on the Mac when it starts (#3851).
- Multiple replicas share the sweeps that run once: each of four sweep families has its own leader and fencing epoch, and a family whose sweeps stop ticking is handed to another replica. Replicas that start together share the families; after a rolling restart a family stays with the replica that took it over until that replica gives it up (#4064).
- A run's command start no longer opens a database connection of its own: start locks share two connections per replica, and no longer count against WARDYN_LOCK_POOL_MAX_CONNS (#4064).

### Fixed

- A web or local terminal displaced while it was still opening, for example when the run's owner joins while a helper's terminal connects, now closes with code 1008 and the reason instead of a plain close (#4206).
- While a unit's deciders cannot be read, a security admin or the admin token now decides a hold once at most, and a security admin never decides one on their own run. The decision's audit row says the deciders could not be read. Before, no rule applied until they could be read again, so a hold a rule allowed only once could be decided for the whole run.
- A database that stops answering no longer gets the server's pod restarted by its liveness probe. `/healthz` gives up each of its database reads after half a second and still answers: it leaves out the sign-in help text and says the eBPF sensor's health could not be read. When the database answers again, the server carries on without a restart.
- Computer folders on Kubernetes: a **Both ways** folder now comes back from a run whose agent has exited. The copy back reads the folder from the sandbox's main container, which sees it only on a volume the two share, such as the work folder (`/home/agent/work`) of a run with a disk size, or a drive; anywhere else no copy back runs and the run records why. A Kubernetes runner needs 0.11.0 or later for this.
- A Mac runner no longer reads the System keychain unless the organisation has an MDM device CA set. The organisation now says so each time the runner connects, and turning the CA on or off reconnects each Mac runner within one 15-second ping interval; running sandboxes keep running. Before, the runner read the keychain at every connect and every 6 hours, which showed a standard user an administrator prompt they could not answer. A runner from this release presents no device certificate to an organisation on 0.11.0-rc.3 or earlier, so upgrade the organisation first. [On a managed fleet](docs/operations/macos-vms.md#on-a-managed-fleet) says what Apple's MDM payloads allow for the device identity's key.
- A web terminal opened with a sign-in or a ticket (outside an issuer portal) whose sign-in stopped authorizing it, or whose writer seat was taken over, while its session was still opening, now always closes with its code (4401, or the take-over's) instead of sometimes dropping without one, which the console read as a lost link to reconnect on.
- The VM network relay no longer reads the process-wide DNS resolver setting each time it dials the run's proxy, so a test that swaps that setting no longer races a dial still in flight.
- An interactive run set to open in the agent, with no repository or start folder, now starts the agent only once the sandbox has finished preparing it. On the server's Kubernetes cluster the agent container starts beside its proxy and waits for it, so the first terminal could open before that preparation and start Claude Code on its first-run theme picker, without the run's AWS sign-in profile or proxy certificate. The terminal now says it is preparing the sandbox and starts the agent when that is done.

### Before you upgrade

- With `k8s.rbac.create=false`, add `create`, `get`, `delete` on `services` and `create`, `get`, `update`, `deletecollection` on `endpointslices.discovery.k8s.io` to the runs-namespace Role first; without them every run on the server's cluster fails to start with a 403 that names the verb.
- The chart now renders two ValidatingAdmissionPolicies and their bindings (`<release>-wardyn-keep-service`, `-keep-endpoints`) whenever `k8s.enabled`. They need Kubernetes 1.30 or later serving `admissionregistration.k8s.io/v1`, the chart refuses to render otherwise, and the installer needs permission to create them. An offline `helm template` with no `--kube-version` is not refused: pass the cluster's version.
- The cluster must keep pod source addresses on pod-to-ClusterIP traffic (no kube-proxy `masqueradeAll`), and its CNI must apply NetworkPolicy after Service translation.
- Interactive runs on the server's cluster rely on the agent image's own wait for its proxy, which Wardyn's images have had since 0.10.0. An image built before that, or a custom one without that wait in `agent-run`, may find its first requests refused; nothing leaves the sandbox.
- Each run on the server's cluster now takes one address from the cluster's Service range and counts against a `services` or `count/services` quota in the runs namespace. Wardyn's capacity check does not count Services, so a full quota fails the run's start with a 403.
- Rolling back to an earlier release with keep off leaves the Service and EndpointSlice of each run started on this one when that run ends. Delete them per ended run by its `wardyn.run-id` label, as docs/operations/kubernetes-agent-sandbox.md says; never delete a live run's Service.
- If you write the Kubernetes runs Role yourself (`k8s.rbac.create=false` on the `wardyn` chart, or `rbac.create=false` on the `wardyn-runnerd` chart), add `watch` to its `pods` rule in each runs namespace. Without it nothing fails and the runner still starts: Wardyn checks its pods on a timer as before and logs one warning per namespace.
- With the image builder on, the first pass after the upgrade removes reusable custom-image wraps (`wardyn-byoi/reuse:<key>`) built more than a week ago that no run has been started on for a week.
- Migration `0411_run_history_tombstones` adds a table, grants the app role (every role granted `UPDATE` on `agent_runs`) `SELECT, INSERT, UPDATE` on it, and changes no row. On a split-role install, grant the app role `DELETE` on `agent_runs` before you set `WARDYN_RUN_HISTORY_RETENTION_DAYS`.
- Kubernetes: Wardyn now refuses to boot when a pinned CC2 or CC3 RuntimeClass tolerates a taint but has no `scheduling.nodeSelector`, or cannot be read. It also refuses when `k8s.sandbox.tolerations` tolerates a taint the class tolerates, or a selector key disagrees. Before upgrading, add the selector and remove from `k8s.sandbox.tolerations` any toleration the RuntimeClass already carries; the 0.10.4 Kata recipe put one there.
- There is no rolling upgrade across this release: stop every older replica before the first new one starts. An older replica that keeps running writes format 2 rows too, because the database makes the hash, but its verify sweep and checkpoint signer recompute every row with the old formula and report a chain break at the first format 2 row.
- Upgrade the organisation before its devices.
- An older `wardyn audit verify` reports every new row as altered and exits 1, because it ignores the row's format and salt: update the CLI before you verify a new export.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0416_machine_snapshots` grants `SELECT, INSERT` on `run_fork_sources`,
  `SELECT, INSERT, DELETE` on `machine_snapshot_holds`, `SELECT, INSERT, UPDATE` on `run_dispatch_secret_facts`, and
  `SELECT, INSERT, UPDATE, DELETE` on `machine_snapshots`, to every role that was granted `DELETE` on `run_attach_leases`,
  other than that table's owner. If the app role is not one of those roles or a member of one, grant it the same on each
  table as soon as the migration has run. The `ALTER DEFAULT PRIVILEGES` step in Operations does not cover the three
  tables granted fewer verbs: the migrations take every other privilege on them away from every role but their owner.
- Sites are off until an admin sets `features.org_sites.enabled` in the site config. While they are off, where a run goes and what its record and audit row say do not change. Migrations `04xx_org_sites` and `04xx_run_site` add the tables `org_sites`, `org_site_pools` and `org_site_drives` and the column `agent_runs.site_id`, and grant the app role the new tables on split-role installs. Stop every wardynd older than 0.11 first: an older server cannot read a run that a site's default pool placed.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `org_sites`, `org_site_pools` and `org_site_drives` to every role that was granted `UPDATE` on `runner_pools`, other than that table's owner. An install that granted by hand grants the new tables to the role that updates runner pools.
- Each replica holds 2 more database connections for locks; budget max_connections for them.
- Stop every older replica before this release's first replica starts: a sweep family is fenced against an older
  replica only while every replica runs this version.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, UPDATE` on
  `sweeper_families` to every role that was granted `UPDATE` on `sweeper_leader`, other than that table's owner. If the
  app role is not one of those roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT
  PRIVILEGES` step in Operations, grant it the same on the table as soon as the migration has run. Until then no
  replica leads the sweeps that run once.

## [0.11.0-rc.3] — 2026-11-25

### Fixed

- This candidate carries every fix in 0.10.5 (see the 0.10.5 section below), which 0.11.0-rc.1 and 0.11.0-rc.2 did not include.
- In container and Kubernetes runs, `git` now trusts the run's certificate bundle (`GIT_SSL_CAINFO`), so cloning from an HTTPS remote works behind a TLS-inspecting proxy. Repositories declared on the run were not affected.

## [0.11.0-rc.2] — 2026-11-25

### Added

- The control plane records when it could not be reached, when each runner's link was down and when its own proxies stopped renewing, so that a later release can tell an outage from a failed proxy (#4082).
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE` on `cp_heartbeat`,
  and `SELECT, INSERT, UPDATE, DELETE` on `outage_windows`, to every role that was granted `UPDATE` on `agent_runs`, other
  than that table's owner. If the app role is not one of those roles or a member of one, and does not pick up new tables
  through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the same on each table as soon as the migration has
  run. Until then the server records no outage window and logs a warning, and refuses every remote runner's session when
  the runner connects; a server with no remote runners loses only the windows.
- A macOS sandbox can require the Mac's MDM device certificate: set the MDM CA and its CRL URL in the runner settings; a missing, expired or revoked certificate, or one whose revocation cannot be checked, refuses the sandbox. Off until set. The macOS runner presents the Mac's MDM device certificate. Not yet tried on a real Mac. Migration `0404_runner_device_cert` adds the columns `device_cert` and `device_cert_reported_at` to `runners`. (#2975)
- Machine kinds by runner trust class (#2950): a super admin can deny a machine kind (container, Linux VM, macOS VM) on runners of one trust class (personal, company-managed, organisation cluster) with PUT /runners/settings. A new local run on a registered runner is never placed on a denied pair, and a pool places it on a class that admits it; the organisation's own executor is not judged. A macOS VM still runs only on a company-managed Mac.
- Agent rules (#2949): an admin or security admin sets rules for an agent harness (sites it may reach or not, desktop directions, withheld credentials, tool rules, pushes, recording, idle stop, and the harness's own sandbox and approvals). Every run that includes that agent is narrowed by them on any runner, a person's own laptop included. A run without the agent is not. The run's policy names the layer. Writes are held for a second security admin when the second-person switch is on.
- Migration `0405_agent_rules` creates `agent_rules`: one row per harness holding its walls and inner walls, with a version.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `agent_rules`
  to every role that was granted `UPDATE` on `delegates`, other than that table's owner. If the app role is not one of those
  roles or a member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations,
  grant it the same on the table as soon as the migration has run. Until then agent rules cannot be read or written, and a
  run that includes a harness is refused.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Desktop views can show a watermark naming the viewer and the run, and an admin can require it in site config (`desktop_watermark.required`).

### Changed

- The AI gateway test (agentgateway in front of a fake model and MCP server) now runs on every release candidate and gates the release.
- Server egress proxies post decisions in batches of up to 128 once the control plane says it takes them, and each batch is appended under one audit lock; a retried batch adds no duplicate rows unless the proxy's clock is more than 10 minutes behind the control plane's or 5 minutes ahead, and rows decided while the control plane was unreachable are labelled. The audit chain format is unchanged. (#4063)

### Before you upgrade

- If you move the control plane back to an earlier release while server proxies run, each proxy's first batch after the move is stored there as one empty egress row before the proxy goes back to single posts; its decisions are then posted one by one.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): migration `0404_runner_device_cert` only adds two columns to the existing runners table and creates no table, so it grants nothing and needs no grant by hand: the app role keeps the access to that table it already has.
- Rolling back to an earlier release and then writing site config there clears the MDM device CA; set it again after upgrading again.

## [0.11.0-rc.1] — 2026-11-24

### Added

- `wardyn run forward` reaches a run's port through the organisation when the SSH gateway is off, if the operator sets `WARDYN_ATTACH_FORWARD` (off by default). Each connection takes its own attach ticket, keeps the SSH gateway's bounds (a service identity's run takes no forward, its sponsor's ticket included), is checked again every 30 s and writes a `run.port.forward` audit row (#3281).
- The organisation's assistant settings. `GET` and `PUT /assistant/settings` (super admin) hold which purposes (Compose, Review) are on, which model providers may serve each and with which models, whether run history may be sent as host counts, and the record kinds that are never sent. A change that only narrows applies at once; one that widens is held for a second super admin whatever `WARDYN_GOVERNANCE_SECOND_HUMAN` says, and is refused in local mode. `GET /me/assistant?purpose=` tells any signed-in person whether they can use it, and why not. Each applied change writes an `assistant.settings.write` audit row.
- A held governance change can need more than one approver. `WARDYN_GOVERNANCE_MIN_APPROVALS` (flag `-governance-min-approvals`, 0 to 9) sets the fewest approvals a change of a kind with more than one decider needs; the default `0` leaves every change to one approver. An approval counts only while its person is still eligible, and a person can take their own back with `DELETE /governance/changes/{id}/approval`.
- Assistant sessions. A signed-in person can see the exact records a first message will carry (`POST /assistant/preview`), then start a session that composes a run, unit or template or reviews a held change (`POST /assistant/sessions`, with messages, edits, an event stream, and `DELETE` to end it). A session is its person's own: another person's answers 404. It starts only while the assistant is on in the assistant settings, its run counts against the person's `max_concurrent_runs`, and `assistant.session.start`, `assistant.session.end` and `assistant.suggestion.create` are audited.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_approval_counts` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `governance_change_approvals` to every role
  that was granted `UPDATE` on `governance_changes`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_session_events` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- Split-role installs (`WARDYN_PG_MIGRATE_DSN` set): this release's migrations grant `SELECT, INSERT, UPDATE, DELETE` on `assistant_sessions` to every role
  that was granted `DELETE` on `run_attach_leases`, other than that table's owner. If the app role is not one of those roles or a
  member of one, and does not pick up new tables through the `ALTER DEFAULT PRIVILEGES` step in Operations, grant it the
  same on the table as soon as the migration has run.
- The Walls view's topology and run routes (`GET /api/v1/walls/topology`, `GET /api/v1/runs/{id}/walls`), for the 3D view. Its stream routes answer 501 until the live stream ships.
- Site config has a `features` block for the features that are new in 0.11 and off until an admin turns them on, one key each: `org_sites`, `windows_vm`, `run_move`, `machine_snapshots`, `local_window`, `preview_urls`, `component_request_rules` and `org_runner_drives`. A key whose feature this release cannot turn on yet is refused with `feature_unavailable` by a write that turns it on or sets it, and reads off whatever is stored. `GET /setup/status` reports each feature that is on under `features`.
- An operator can let a person reach a run over the SSH gateway with no registered key: `GET /runs/{id}/ssh` takes a 30-second single-use ticket minted at `POST /runs/{id}/attach/ticket` (`WARDYN_SSH_TICKETS`, off by default). A ticket names what it opens, so one minted for a command opens no terminal (#3279).
- An attach ticket minted for a port forward (`purpose=attach-forward`) opens only that forward and only its ports, and does not count against the run's terminal sessions.

### Changed

- With the SSH gateway off, `wardyn run forward` now asks the organisation first, and its one-line refusal names `WARDYN_ATTACH_FORWARD`.
- `PUT /site-config` carries the stored `assistant` block forward and answers `400 assistant_settings_via_own_route` when the document names a different one.
- wardynd now starts when the identity provider does not answer, if it has booted with that issuer before: sign-in stays closed and is retried in the background, logouts the provider sends meanwhile are held and applied, and existing sessions, API tokens and runs keep working.

### Security

- The agent images now carry GitHub CLI 2.105.0, built with `golang.org/x/net` v0.62.0. The earlier images carried 2.103.3, built with
  `golang.org/x/net` v0.60.0, which image scanners flag for CVE-2026-78661 and CVE-2026-97045 and can refuse to admit.

### Before you upgrade

- The features new in 0.11 are off after the upgrade, and none of them does anything until an admin turns it on under `features` in site config. A site config saved from a later release that turns on a feature this release cannot turn on yet is refused on restore with `feature_unavailable`: take that key out, or set it to `{"enabled": false}`, and apply it again.
- A switch already stored, by a downgrade or a database edit, takes effect with no new write once a release that can turn that feature on starts. Before you upgrade from 0.10.x, read the stored block with `psql "$WARDYN_PG_DSN" -Atc "SELECT config->'features' FROM site_config"`: `wardyn site-config get` on 0.10.x does not show it. Or upgrade first, then check `features` with a 0.11 or later `wardyn site-config get` and `GET /setup/status`, and turn off what you do not want.
- A migration adds two columns to attach tickets; older replicas ignore them. Turn on `WARDYN_SSH_TICKETS` only after every replica runs this release. An older replica does not read a ticket's purpose: while one is serving, a ticket minted for a port forward also opens a terminal there (its minter may open that terminal anyway). Turn on `WARDYN_ATTACH_FORWARD` only after every replica runs this release, or turn it off for the upgrade if it is already on.
