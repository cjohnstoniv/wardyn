> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Monitoring

- `GET /metrics` on the console port needs operator access: an admin bearer or a signed-in operator's session. It sits next to the unauthenticated `/healthz` and serves Prometheus text exposition, stdlib-only, no client library. For a scraper with no credential, see [the dedicated listener](#scraping-without-a-credential-the-dedicated-listener).
- `/healthz` stays the liveness/component surface; `/metrics` is the trend surface.
- Audit sinks (`WARDYN_AUDIT_SINKS`, [ENV.md](../ENV.md)) are the event stream for SIEMs — metrics carry no per-run detail.

## Counters and gauges

| Name | What it counts |
| --- | --- |
| Runs by terminal state, approval decisions by outcome, egress denies, credential mints, sandbox launch-latency sum/count | The base counters. Every one only moves on success, so two gauges sit beside them: a dead store and an idle cluster otherwise scrape identically. |
| `wardyn_store_up` | Gauge, 1 when Postgres answers the same bounded ping `/readyz` makes. A ping, not proof of work: a reachable pool can still fail individual queries. |
| `wardyn_runner_up` | Gauge, per replica: 1 when its last probe of the sandbox runner's substrate succeeded, 0 when not; absent with no runner. Not part of `/readyz`; the `substrate_health` row of `/setup/status` says which way it failed. |
| `wardyn_sweep_last_tick_seconds{sweep,result}` | Gauge, Unix seconds. `result="attempt"` is when the sweep last started a tick, `result="success"` when it last finished one without error. A follower reports the leader's ticks. See [Substrate and sweep health](#substrate-and-sweep-health). |
| `wardyn_audit_partitions_ahead` | Gauge. Months past the current one with an attached audit partition, counted up to the first missing month. A write into a month with none fails and waits in the spool; `/setup/status` warns (`audit_partitions`) below 3. See [Audit retention](../OPERATIONS.md#audit-retention-the-attested-partition-drop). |
| `wardyn_audit_spool_lines` | Gauge. Audit events waiting in the local JSONL fallback spool. A value that never returns to 0 means the drain loop isn't working; mid-drain it can read lower than the file's line count. |
| `wardyn_audit_spool_bytes` | Gauge. Size in bytes of that spool file on disk. It can read above what the lines imply until a drain compacts the file; one that keeps growing while the lines do is a spool filling its volume. |
| `wardyn_portal_issuer_refresh_failures_total{issuer_key,portal,source,cause}` | Counter. A failed refresh of an issuer portal's discovery document or keys. `portal` is the live portals' delegate id (empty if none), `source` is `scheduled` or `unknown_kid`; `cause` is the coarse cause. Meanwhile its exchanges answer 503. |
| `wardyn_audit_spool_quarantined_total` | Gauge. Events the store permanently refused, still in the quarantine file. Non-zero means the trail is missing them. It falls when a start re-feeds lines (a counter before 0.11.1: read the value, not a rate). |
| `wardyn_audit_spool_torn_total` | Spool lines dropped as unparseable, such as a torn tail from an ENOSPC or a partial write. Distinct from a store refusal: these never parsed far enough to be replayed, so they are not in the quarantine count. |
| `wardyn_audit_outcome_refused_total` | Audit events refused before the store because their `outcome` was not `success`, `failure` or `denied`, each also logged at error level with its action. Non-zero is a code defect: report the logged action. |
| `wardyn_lock_holds_over_limit_total` | Counter, per replica. Holds of a run's lock past their 10-minute limit, each counted once and logged at WARN with the functions that took it. The watchdog never frees the lock or cancels the holder's work. |
| `wardyn_approval_expiry_row_failures_total` | Counter, per replica. Stale approvals a finished expiry sweep could not expire, counted on every sweep that meets them. A steady climb is a wedged row: the ERROR log `wardynd: approval sweep error` names it. |
| `wardyn_audit_sink_drops_total{sink}` | Events an off-box SIEM sink dropped (buffer overflow or retry exhaustion). Counts sink loss only: a row can reach a sink whether or not Postgres took it. For rows Postgres did not take, see the spool gauges above. |
| `wardyn_audit_sink_redaction_config{sink,digest}` | Gauge, always `1`, one series per audit sink on this replica. `digest` names the sink's `redact` rules and key id, or `none`. `count by (sink, digest)` across replicas shows whether every replica runs the same rules. See [Export redaction](../ENV.md#export-redaction-redact). |
| `wardyn_otlp_metrics_push_failures_total` | OTLP metrics pushes that did not reach the collector: an encode error, a transport error or a non-2xx reply. Present only with an `otlp_metrics` block; per replica. See [OpenTelemetry metrics](#opentelemetry-metrics). |
| `wardyn_audit_checkpoint_lag_rows` | Gauge. Audit rows appended since the last signed checkpoint, as of this replica's last signer tick. Process-local: only the replica that signs a tick updates it, so read it from every replica. Staying high means signing stopped or fell behind. |
| `wardyn_audit_checkpoint_last_timestamp_seconds` | Gauge, Unix seconds this replica last wrote a signed checkpoint; 0 if it never did. Process-local. |
| `wardyn_audit_checkpoint_failures_total{reason}` | Counter by `key_unavailable`, `chain_break`, `foreign_row`, `write`, `hybrid_unavailable`, `hybrid_start_wait`. Process-local. See the reasons below ([details](../OPERATIONS.md#signed-checkpoints-and-receipts)). |
| `wardyn_audit_delivery_lag{destination}` | Gauge. Rows not yet acknowledged by the collector (head seq minus acknowledged seq, never below 0). Only with `"delivery": "acknowledged"` on the webhook sink. Rising with a healthy collector means the loop stopped: check `wardyn_audit_delivery_halted` and the leader's log. |
| `wardyn_audit_delivery_oldest_undelivered_age_seconds{destination}` | Gauge. Age of the oldest audit row the collector has not acknowledged; 0 when caught up. |
| `wardyn_audit_delivery_last_ack_timestamp_seconds{destination}` | Gauge, Unix seconds of the collector's last acceptance (HTTP 2xx); 0 if it never accepted. |
| `wardyn_audit_delivery_halted{destination}` | Gauge. 1 when the collector answered a terminal 4xx (not 408 or 429) and delivery is halted until wardynd restarts or another replica takes over delivery. The checkpoint's `last_error` holds the status, never the token. |
| `wardyn_audit_delivery_resets_total{destination}` | Counter. Times retention or a table reset removed the row at the checkpoint and delivery resent from the oldest retained row. Each one is also an `audit.delivery.reset` audit row. Non-zero means the collector may have missed events; see [Acknowledged delivery](../ENV.md#acknowledged-delivery-delivery-acknowledged). |
| `wardyn_approval_notify_failed_total{channel}` | Approval notifications dead on a channel: five failed sends, a non-retryable response, or still unsent an hour after due. Each also writes an `approval.notify.failed` audit row. Present only while `WARDYN_APPROVAL_NOTIFY` is set; per replica. |
| `wardyn_approval_notify_suppressed_total{channel}` | Approval raises that created no notification because their route's past hour held too many tier-0 outbox rows for them. The approval itself still exists and shows in the console. Only present while `WARDYN_APPROVAL_NOTIFY` is set; per replica. See [Approval notifications](../OPERATIONS.md#approval-notifications). |
| `wardyn_runs_active{state}`, `wardyn_runs_unschedulable`, `wardyn_runs_cpu_millis_held{runner}`, `wardyn_runs_memory_mib_held{runner}`, `wardyn_runs_oldest_active_seconds` | Gauges. The fleet from a 15-second snapshot per replica, with no owner label. Aggregate with `max()` across replicas, never `sum()`. A scrape whose snapshot cannot refresh omits them, never writes zero (read `wardyn_store_up`). |
| `wardyn_egress_list_sources_failing` | Gauge. The list sources whose last refresh failed, from the same 15-second snapshot. Aggregate with `max()`. A scrape whose snapshot cannot refresh omits it, never writes zero. The OTLP metrics push carries it unchanged. |
| `wardyn_service_token_soonest_expiry_seconds` | Gauge. Seconds until the earliest expiry of a live service token, with no identity label. Aggregate with `min()`. Omitted, never zero, when none expires or the read fails. Alert below `N * 86400`; revoke replaced tokens. |
| `wardyn_drive_refusals_total{reason}` | Runs refused their user drive, by reason. A signal for the drive-claim allocator, not the audit pipeline. |
| `wardyn_drive_probe_errors_total` | Counter. Docker `host_path` drive agent-readability probes that could not run at all. The probe fails open: the caller falls back to "cannot tell" rather than refusing (`WARDYN_DRIVE_PROBE_IMAGE`, [ENV.md](../ENV.md)). |
| `wardyn_runner_pool_queue_depth{pool_id}`, `wardyn_runner_pool_slots_used{pool_id}` | Gauges. Runs waiting in each runner pool's queue and runs holding a slot there, from a 15-second snapshot; aggregate with `max()` across replicas, never `sum()`. The label is the pool's id, never its name or an owner. |
| `wardyn_runner_pool_queue_wait_seconds{outcome}` | Histogram. How long runs waited in a pool's queue, by how they left it: `started`, `timeout`, `cancelled` or `refused`. A run cancelled by its pool's removal counts the time it waited. |
| `wardyn_run_start_phase_seconds{phase,confinement_class}` | Histogram, for runs that reached RUNNING: `before_dispatch` (any pool queue wait included), `prepare`, `create`, `confirm` (the proxy's confirmation) and `total`. The class is `CC1`, `CC2`, `CC3` or `unknown`. |
| `wardyn_run_start_warm_seconds{phase,warm_pool}` | Histogram of `create` and `total` for runs that reached RUNNING on a Kubernetes runner with warm pools. `warm_pool` is `claimed`, `no_ready` or `no_fit`; a placeholder list that fails counts as `no_ready`. Runs no pool serves are not counted. |
| `wardyn_run_cpu_usage_seconds{confinement_class,source}`, `wardyn_run_memory_working_set_peak_bytes{confinement_class,source}` | Histograms. One observation per run after its end: CPU seconds, and peak working set. See [What a sandbox costs](#what-a-sandbox-costs). |
| `wardyn_run_usage_unmeasured_total{confinement_class}`, `wardyn_run_usage_partial_total{confinement_class}` | Counters. Ended runs with no reading, and runs that hit the 64-instance cap. |
| `wardyn_run_usage_tick_seconds` | Histogram. How long the leader's usage ticks take, readings and observations together. It is the leader's own, in process, so it is zero on a replica that is not the leader. |
| `wardyn_http_request_seconds{route}` | Histogram. Time to answer a request, by the route pattern it matched, or `unmatched`. An attach or stream counts its whole session, so read those routes apart. Per replica. |
| `wardyn_run_exec_overhead_seconds{phase}` | Histogram. Wardyn's own time on a `POST /runs/{id}/exec`, apart from the command: `start` (request to the command starting; on Kubernetes it includes the exec container's start), `reply` (command's end to the answer) and `total`. Per replica. |
| `wardyn_revocation_seconds{kind}` | Histogram. Time to confirm a change that takes access away. Kind `narrowing_readback` is a live egress edit that narrowed a proxy in place; a revive-path, refused or undone edit is not counted. Per replica. |
| `wardyn_revocation_seconds{kind="kill"}` | Histogram. A person's kill (`POST /runs/{id}/kill`) or an agent's kill of its child run: from the request until the run's credentials were revoked and the sandbox and its proxy were confirmed stopped. MCP sandboxes are ended, not confirmed. Per replica. |
| `kill` timing: what it leaves out | On Kubernetes it can include the background confirm, up to 60 seconds later. Not counted: a run's or child run's stop queued on its runner, a queued or sandbox-less run, a repeat kill, a failed step, an unconfirmed stop. |
| `kill` timing: what the tree wait skips | The wait for a run's descendants does not cover a child the kill moved to KILLED before its sandbox reference was stored, or one that ended COMPLETED, FAILED or STOPPED with its sandbox still held. |
| `wardyn_revocation_seconds{kind="suspend"}` | Histogram. A person's suspension (SCIM or portal), from its start until this replica dropped the sessions it reuses without a database read. Read the highest. Includes clock difference. A replica that missed the notice stops within 30 seconds. |
| `wardyn_egress_decision_record_seconds{decision}` | Histogram. From a proxy taking a request to wardynd saving its decision row, for proxies that post directly. Stored rows only: see below. Includes any approval wait. A negative time reads as 0; a proxy clock behind wardynd's inflates it. |
| `wardyn_run_start_wait_seconds{reason}` | Summary (sum and count). Time a sandbox still being created spent waiting on each substrate reason, such as pulling an image, waiting for a node, or a reference that will not pull. See [Start deadlines](../OPERATIONS.md#the-start-deadlines). |
| `wardyn_sso_refresh_total{outcome}` | Control-plane AWS SSO `CreateToken` renewal attempts (`awssso_refresh.go`), by `success`, `spent`, `transport_error` or `unavailable`. It graphs the same distinction the `harness.credential.refresh` audit row's `spent` field and expiry check make. |
| `wardyn_credential_reauth_total{outcome}` | Counter. Mid-run model-credential re-auth workflows, by outcome: `requested`, `resolved`, `expired`, `cancelled` or `timeout`. The timeout series is the one to watch for a sign-in nobody answered; the egress deny counter does not count it. |
| `wardyn_credential_reauth_wait_seconds` | Summary (sum and count). How long a re-auth request stayed open, from the raise to the sign-in that answered it. |
| `wardyn_groundtruth_observed_total{node}`, `wardyn_groundtruth_dropped_total{node}`, `wardyn_groundtruth_dropped_unmapped_total{node}`, `wardyn_groundtruth_observed_by_kind_total{node,kind=…}` | Counters. The eBPF ground-truth sensor's cumulative counts, one series per node, kept while the node is listed. `/healthz` publishes the verdict only. Omitted while `ebpf_groundtruth` reads `unavailable`. |
| `wardyn_groundtruth_observed_live`, `wardyn_groundtruth_dropped_live`, `wardyn_groundtruth_dropped_unmapped_live`, `wardyn_groundtruth_observed_by_kind_live{kind=…}` | Gauges. The same counts summed over the live nodes. Alert on them as levels, and use `sum by (…) (rate(…_total[5m]))` for a fleet rate. |
| `wardyn_auth_failed_suppressed_total` | Audit rows a rate limiter dropped: `auth.fail` and SSH or ticket refusals. The trail stops describing the volume, so a credential-stuffing run reads quieter than a few typos. Alert on this series, not the audit row count. |
| `wardyn_auth_store_errors_total` | Requests an authentication path couldn't decide because its store read failed and answered `503`. The SSO path records `auth.fail`; every other path records nothing. |
| `wardyn_ssh_connections_refused_total{bound}` | SSH gateway connections closed at a [bound](../SSH.md#bounds): `handshake`, `source`, `established` or `principal`; per replica. |
| `wardyn_device_ingest_failures_suppressed_total` | Counter. Refused device audit pushes whose `device.audit.ingest` row was folded into a streak or dropped by the per-device rate limit. |
| `wardyn_model_tokens_total{vendor,direction}` | Model tokens counted from providers' answers. `vendor`: `anthropic`, `openai`, `bedrock`, `ollama` or `other`. `direction`: `input`, `output`, `cache_read`, `cache_write` or `reasoning`. No run label. A count that would pass 9,223,372,036,854,775,807 is left out. |
| `wardyn_org_federation_lag` | Gauge, on a hybrid laptop only. Local audit rows the organisation has not yet acknowledged. See [Managed laptops](hybrid-laptops.md). |

- `wardyn_audit_checkpoint_failures_total` reasons:
  - `hybrid_unavailable` counts a tick that signed nothing because `WARDYN_AUDIT_REQUIRE_HYBRID` is set and a hybrid checkpoint could not be written.
  - `hybrid_start_wait` counts a tick that signed nothing after a hybrid checkpoint while a starting replica had not written its capability row yet, at most 5 in a row.
  - `chain_break` and `foreign_row` stop signing until restart, except a late retired-key checkpoint: it counts, and signing continues from a new genesis.
- `wardyn_run_start_phase_seconds` writes every phase and class pair, zeros included. Use `sum by (le, phase)` for the old shape.
- The four run usage families above are cumulative since the upgrade and are read from the database on a 15-second snapshot, so every replica reports the same values.
  - Aggregate across replicas with `max()`, never `sum()`.
  - They are omitted, never zero, while the store cannot be read.
  - `source` is `cgroup`, `metrics_api`, `runner` or `reserved`, and every pair is written.
- The `wardyn_runner_up` probe is one read-only call (Kubernetes: a namespaced pod list of limit 1, which the chart's Role already grants; Docker: a daemon ping), cached for 5 seconds and bounded by a 3-second deadline.
- The held figures are summed per runner kind, never across kinds: the basis is requests for `k8s` and caps for `docker`. They are configured reservations, not observed use.
- `wardyn_sso_refresh_total{outcome="spent"}` increments once per refresh token AWS retires, at the `CreateToken` call that discovers it. Later dispatches on that token short-circuit uncounted, so the series reads how many sessions AWS retired, not how many times people hit a dead one.
- A climbing `transport_error` or `unavailable` series means the SSO-OIDC endpoint itself is in trouble.
- `wardyn_egress_decision_record_seconds` counts a decision once its row is written to the audit log; not one the audit spool kept for its drain, nor one whose row could not be saved.
  - It covers stored decision rows only. A DNS query's row and a scan bypass's row are best-effort: a failure to store one is not itself answered 503, and it is not timed.
  - A batch that holds one of them beside a durable decision row that was not stored is answered 503 as a whole.
  - In server mode (wardynd's own Docker or Kubernetes driver), a must-record send waits until wardynd has kept a record of it (`egress.reserve`, [AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md)). When that does not happen in time, the request is not sent and is answered 503 with `Retry-After`.
    - A must-record send carries a credential the proxy added, uses a method other than GET, HEAD or OPTIONS, was released by an approval, or opens a tunnel the proxy cannot read.
    - This needs the server's proxy image to be proven to load it. Only the release image `ghcr.io/cjohnstoniv/wardyn-proxy:<release>`, of 0.12.0-rc.1 or later, is proven by its tag. A pinned digest is proven when this server's release build was stamped with it, or by its content. A mirror's tag proves nothing. Any other image reserves nothing.
    - Every other request is forwarded without waiting for its decision row. A full queue drops rows and records a dropped-decisions count row.
  - A registered runner's proxy admits each decision row to its runner's spool before forwarding the request.
- `wardyn_audit_partitions_ahead` is left out when wardynd cannot read it (`/setup/status` then warns that it could not be checked), so alert on its absence while `wardyn_store_up` is 1, as well as on a value below 3.

## Model token usage

- Each run's page shows input, output and cache-read tokens per model; `GET /api/v1/runs/{id}/model-usage` adds cache-write and reasoning. All come from the provider, never estimated. They are readable by the run's owner and admins, for a finished run too.
- Counts are the provider's. Anthropic and Bedrock input excludes cache tokens; OpenAI input includes cached tokens. Read each model's line by its `vendor`; the totals add the fields as reported.
- A call reported `unknown_shape` keeps its path only as an OpenTelemetry `url.template`. The brokered route's prefix, public model-API words (`deployments`, `chat`, `infer`) and versions (`v1`) are kept; every other segment is `{id}`, with no query string. Token counts, batches and files are not recorded. A route a provider declares (`inference_paths`, [gateways](model-gateways.md#inference-paths-a-provider-declares)) is counted, not `unknown_shape`.
- It is on by default. `WARDYN_MODEL_USAGE=off` stops it ([ENV.md](../ENV.md)). A remote or hybrid laptop runner needs it set on the runner too; until then wardynd drops and does not count that runner's records.

| Not counted | Shown as |
|---|---|
| An encrypted connection to a model host that Wardyn did not open | `opaque_tunnels`: tunnels, not calls, counted whether or not content inspection is on |
| A Chat Completions stream without `stream_options.include_usage` (Wardyn does not rewrite the request) | uncounted, `stream_without_usage` |
| A stream cut before its final usage | partial, `stream_cut`, with the figures that had arrived; uncounted, `stream_cut`, when none had |
| An answer whose `usage` is missing, for example from a gateway that omits it | uncounted, `no_usage` |
| A brokered model call (the `/wardyn/llm/*` route or an Azure Foundry gate) to a path no parser reads, such as a gateway's own inference route | uncounted, `unknown_shape`, with its route in `uncounted_url_templates` (at most 20 per model line, the rest under `other`) |
| A body over 8 MiB, one that does not parse, or a coding Wardyn cannot decode | uncounted, `body_oversize`, `parse_error`, `undecodable` |
| The meter itself failing | uncounted, `meter_error` |
| The calls of a model line whose counts add up past 9,223,372,036,854,775,807, or would take a total of the view past it | uncounted, `count_out_of_range`, in the line and the totals |
| Batch APIs, whose results are fetched later as files, and upgraded (WebSocket) sessions | not seen |
| An answer that is not a success | not billed, so not recorded |

## OpenTelemetry logs

- The `otlp` audit sink sends each audit row to an OpenTelemetry collector as an OTLP/HTTP JSON log record; setup and the record shape are in [ENV.md](../ENV.md#opentelemetry-logs-otlp).
- It is best-effort logs, not lossless: a full queue or a batch that fails every retry is dropped and shows in `wardyn_audit_sink_drops_total{sink="otlp"}`. The drop says nothing about the database copy; the spool gauges do.
- A 2xx reply that reports rejected records in `partialSuccess` adds that count to the same counter; the accepted records are not resent and the collector's message is not logged.
- Spans are opt-in. With `"traces": true` on the sink, each run-scoped audit row also goes to `<endpoint>/v1/traces` as one zero-length span named for its action, with `wardyn.run_id`, `wardyn.correlation_id`, `wardyn.outcome`, plus `wardyn.client` and `wardyn.environment` when declared. The row's log record then carries the same `traceId` and `spanId`. A traced run's spans are zero-length, except its call spans (see [Call spans](#call-spans)).
  - A correlation id that is a valid W3C `traceparent` puts the span in the caller's trace, under the caller's span. Valid means `00-<32 hex>-<16 hex>-<2 hex>`, lowercase, with a trace id and parent id that are not all zeros.
  - Any other correlation id gives a trace id derived from it. A run with none uses its run id. A row with no run has no span.
  - Spans use the logs' batching, retries and drop counter, counted per span. A row's ids are fixed by the row, so a retry sends the same ones.
- Every run-scoped row an audit sink receives carries the run's declared client and environment as `data.run_client` and `data.run_environment`, while the exporting replica holds the run's complete masking. A value that holds a registered secret is left off. Wardyn owns both keys: a row's own key of either name is removed. The stored trail does not carry them.
- The rows written before the masking is complete (`run.create`, `run.ceiling.reassert`, `run.upstream_proxy.resolve`) carry the client and environment unmasked, so never put a secret in either.
- With a Collector in front of the `otlp` sink, redact there with the `redaction` processor and leave the sink's `redact` unset. With no Collector in front, use the sink's `redact` block.

```yaml
processors:
  redaction/wardyn:
    allow_all_keys: true
    blocked_key_patterns: ["^wardyn\\.actor$", "^wardyn\\.target$"]
    hash_function: hmac-sha256
    hmac_key: ${env:WARDYN_REDACT_KEY}
    summary: info
```

- The Collector sees `wardyn.target` on every log record, so it hashes run and person targets too. Spans carry no actor or target.
- The sink exports no metrics. The separate `otlp_metrics` block does; see [OpenTelemetry metrics](#opentelemetry-metrics).

#### Run tracing

- Turn on `features.run_tracing` in the site config (`PUT /site-config`) to give each new run its own W3C trace. It
  needs the `otlp` sink with `"traces": true`; the switch is refused (`run_tracing_needs_traces`) otherwise. Run this
  release's proxy image first: an older one refuses a traced run's configuration, and the run does not start.
- Wardyn makes each traced run's trace id; `GET /runs/{id}` returns it as `trace_id`. When the run's `correlation_id`
  is a W3C `traceparent`, the run's root span links to that span; the run does not join that trace.
- The run's root span is `wardyn.run`. Every span Wardyn exports for the run is in its trace.
- The root span starts at dispatch, once the run's masking is complete, not at create. A run that ends before then
  gets its root span when it ends, with no caller link.
- `run.create`, `run.ceiling.reassert` and `run.upstream_proxy.resolve` are written before the run's masking is
  complete. When the run's `correlation_id` is a W3C `traceparent`, every configured audit sink gets it on those three
  rows, with run tracing on or off.
  - It is caller-supplied and copied unmasked while the exporting replica lacks the run's complete masking: put only
    trace context in it, never a secret.
  - The choice is made when the row is exported, from whether that replica then holds the run's complete masking, not
    from the stored `mask_scope: globals_only` label. A row held for re-sealing can be exported after the run is
    covered, and then gets an ordinary, masked id.
  - `run.create` is also written for some failures after the sandbox was created.
  - Any other correlation id is caller-chosen text (up to 128 characters of letters, digits and `. _ : / -`).
    It stays off while the exporting replica lacks the run's complete masking, and goes out masked once it holds it
    ([`correlation_id`](../sdk.md#scheduled-runs)).
- Every traced run's sandbox gets `TRACEPARENT`, naming the run span, and `OTEL_RESOURCE_ATTRIBUTES` with
  `wardyn.run_id`. Most SDKs do not read `TRACEPARENT` on their own: extract it once at start with the SDK's
  propagator (the OpenTelemetry "Environment Variables as Context Propagation Carriers" specification) and start
  your root span under it.
- With `"sandbox_traces": true` on the `otlp` sink, and while the run's `data_out` is `allowed`, the sandbox also gets
  `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (the run's proxy), `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=http/protobuf` and
  `OTEL_EXPORTER_OTLP_TRACES_COMPRESSION=none`. Its spans then reach your collector through Wardyn, with no
  credential in the sandbox.
- Wardyn sets these names after a component's config and before secret grants: a component's value is replaced, a
  grant naming one is skipped, and Wardyn keeps a component's own `OTEL_RESOURCE_ATTRIBUTES` members except
  `wardyn.`-prefixed ones.
- A runner carries a run's trace only when it is this release's wardyn-runnerd or later and Wardyn can prove its
  proxy image is a release image at the runner's release or later. Proof is `ghcr.io/cjohnstoniv/wardyn-proxy` by
  tag, or, on a runner at 0.11.0-rc.12 or later, a copy named by the runner's release digest ([A proxy image mirror](../runner-registration.md#a-proxy-image-mirror)).
- Otherwise the run starts without call tracing: no trace context and no call spans. A `run.trace.drop` row, a span
  in the run's trace, names the cause (`proxy_image` or `runner_version`). A `POST /runs` response also warns; other launch paths write
  the row alone.
- A revive or move of a traced run onto such a runner is refused, and the hint names the cause: `this runner's proxy
  image cannot carry trace` or `too old for trace`.
- Runs on runners get the trace, the run span and these variables; see [Call spans](#call-spans) for when they get call spans.
- wardynd decodes each export from the sandbox and sends its own copy on. It refuses the whole export when a span is not in the run's trace.
- It also refuses an export that breaks a limit: 2048 spans, 128 attributes, events or links per item, 16 KiB per string, values nested 4 deep, no byte values. An export whose `service.name` or scope name starts with `wardyn`, or whose `service.name` is the receiving replica's `otlp` sink `service_name` in any case, is refused too.
- The check is per relay. Each replica compares an export only with its own `service_name`.
- During a rename, with replicas configured differently, or where other Wardyn deployments and other producers share your collector, it does not stop an app using another emitter's name.
- Set one `service_name` on every replica of a deployment, change it on all of them together, and keep it unique among the producers your collector routes by name.
- Attribute data by context the app cannot write: the pipeline or endpoint that received it, the scope `wardynd` on Wardyn's own data, and `wardyn.evidence_source` and `wardyn.run_id` on a relayed resource.
- `service.name` routes data; it does not prove who sent it. A `string_attribute` policy also matches span attributes, which the app writes, so it is no test of who sent a span.
- Wardyn removes every attribute whose key starts with `wardyn.`, then sets `wardyn.run_id` and `wardyn.evidence_source=sandbox` on each resource. Read the run from those two: the app cannot set them. Everything else in a span is the app's own claim.
- OTLP over HTTP with protobuf only, uncompressed. JSON and gRPC are refused.
- The check refuses an export that holds a value registered as one of the run's secrets, and answers `503 otlp_export_unchecked` while it cannot check them all. It does not find a secret the app encoded or split.
- A run whose `data_out` is `review` or `blocked` cannot export its spans at all: use `data_out` to keep content in.
- Each export is an egress decision with `rule_source` `brokered:otlp`, and never counts as activity.
- A collector's failure reaches the app as `503 otlp_collector_unavailable` or `422 otlp_collector_refused`, in an OTLP `Status`.
- When the collector rejects some spans, the app's SDK is told how many. When the collector's answer cannot be read, the SDK gets a warning that some spans may have been rejected.
- When the collector takes every span with a warning, the SDK gets a Wardyn warning saying so. The collector's own text never reaches the app.
- Traces only. Logs and metrics exporters are not pointed anywhere.
### Call spans

- A traced run's proxy writes one `egress.call.end` row per request it sent upstream. The `otlp` sink exports it as a CLIENT span, a child of the run span, from when the proxy took the request to when it was done.
- When the proxy set the `traceparent`, the call span's id is the parent-id the upstream received, so the upstream's own span is its direct child. When the app sent a valid one, the proxy sent it unchanged, and `wardyn.trace.context` is `sandbox` or `foreign`.
- The request's decision rows are zero-length children of its call span and keep their decision fields, the path among them. The call span carries no path.
- Model calls use the OpenTelemetry GenAI semantic conventions (status Development; keys as in Semantic Conventions v1.41.0), MCP tool calls its MCP conventions, other calls the HTTP client conventions.

| Call | Name | Attributes beyond `wardyn.*`, `http.request.method`, `server.address`, `server.port`, `http.response.status_code`, `error.type` |
|---|---|---|
| metered model call | `chat <model>` | `gen_ai.operation.name`, `gen_ai.provider.name`, `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.usage.input_tokens` (cache tokens included, for every vendor), `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_write.input_tokens`, `gen_ai.usage.reasoning.output_tokens`, `gen_ai.request.stream` |
| MCP `tools/call` | `tools/call <tool>` | `mcp.method.name`, `gen_ai.operation.name` (`execute_tool`), `gen_ai.tool.name` |
| anything else | the method | none |

- A partly counted call carries only the counts that were read; an uncounted call carries none.
- With `WARDYN_MODEL_USAGE=off` the call row keeps its times, status and ending but not the model or the counts, so a metered call's span has no GenAI usage attributes.
- Prompts, answers, tool arguments and results, headers, paths and query strings are never on a call span.
- Times are the run proxy's clock; a decision row's span uses wardynd's, so the two can differ by the hosts' skew.
- A runner's call record whose end time is more than 5 minutes ahead of the database's clock at ingest is rejected: its row is written as `call_invalid` and has no call span. Keep each runner's clock within 5 minutes of the organisation's.
- Each call span says who saw it in `wardyn.evidence_source`: `wardyn` when the organisation's own proxy or engine did, `runner_asserted` when a runner reported it.
- A row whose run's trace id could not be read at that moment keeps its log record, with no trace or span id, and gets no span; it is never placed in the caller's trace.
- Runs on runners get call spans when the runner, its proxy image and the organisation are all this release or newer. Their call spans and rows say `evidence_source` `runner_asserted`: the runner reported them, and nobody else can check them. A runner that cannot take them runs the call unchanged, with no call span.
- On a runner that takes call spans, a request whose method is over 64 bytes or whose host is over 253 is refused with `414` `audit_record_too_large` before it is sent. Its call record could not keep them whole.

### Resource, trace ids and samplers

- The `otlp` sink's resource is `service.name` (the sink's `service_name`, default `wardynd`), `service.instance.id` (`WARDYN_AUDIT_SOURCE`, when set), then the sink's `resource_attributes`. Logs and spans carry the same one. The scope is always `wardynd`, so match Wardyn's own data by scope when the service name varies.
- A traced run's own spans that Wardyn relays keep the app's resource, never the sink's. The app sets its own with `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`; a component's `OTEL_RESOURCE_ATTRIBUTES` members reach the run. To mark both alike, use a Collector `resource` processor with `action: upsert` on the pipeline that receives Wardyn's export.
- A traced run's trace id is the one Wardyn made at create, 16 random bytes. The sandbox gets it in `TRACEPARENT` with flags `01`.
- Any other run's trace id comes from the row and is sent nowhere else. It is the trace id of a correlation id that is a valid `traceparent`. Otherwise it is the first 16 bytes of SHA-256 of the correlation id, and otherwise the run id, a random UUID.
- Each span the sink builds from an audit row carries `flags` `1`, the W3C sampled bit, and so does each log record that carries that span's ids.
- A record with no ids gets no flag: spans off, a row with no run, or a row whose run's trace could not be read at that moment. A relayed app span keeps its own flags, and a caller's `traceparent` flags are not copied.
- The sampled bit says Wardyn recorded the data: Wardyn does not sample its own spans, and every run-scoped row is sent. It is not a promise that your collector keeps anything. Retention is your collector's policy.
- No head sampler sees a derived trace id: no `traceparent` or `TRACEPARENT` carries one.
- A caller's `traceparent` with flags `00` (the caller did not sample) still sets the trace id and parent of an untraced run's spans, and those spans still carry `1`. A traced run only links to the caller's trace, so the caller's flags change nothing there.
- The Collector's `probabilistic_sampler` decides each record by its trace id (or `tracestate`), not by the flag.
- A run's spans and its log records share one trace id, but they are kept together only when one processor with the same settings decides them. Separate logs and traces pipelines, different settings, or a `sampling.priority` override can keep one and drop another. Two runs with the same non-`traceparent` correlation id share one trace id.
- A log record with no trace id gives `probabilistic_sampler` nothing to sample by, and the processor refuses it by default (`fail_closed`). For a run's records, `attribute_source: record` with `from_attribute: wardyn.run_id` gives it one. A row with no run has no `wardyn.run_id` either: send those records through a pipeline without the sampler, or set `fail_closed: false` there.
- In `tail_sampling` a trace is one decision. An unconditional `trace_flags` policy keeps every trace that contains a Wardyn span, whatever its other policies say, unless a `drop` policy matches. That includes an untraced run correlated with a caller's `traceparent`: it shares the caller's trace, so the caller's other services' spans are kept with it, even when the caller sent `00`.
- To sample Wardyn's traces down, a `string_attribute` + `probabilistic` `and` policy added beside an unconditional `trace_flags` policy does not help: the `trace_flags` policy still keeps those traces.
- Replace or scope the unconditional policy instead. For example, keep `trace_flags` only inside an `and` with a `string_attribute` on the services that should keep it, and add an `and` of `string_attribute` on your `service_name` with `probabilistic` for Wardyn.
- Scoping changes other services too. A mixed trace that holds Wardyn's spans and another service's is kept when any policy keeps it, so a caller-correlated trace follows the most generous policy that matches any of its spans. Test the policy set against the processor's decision flow before you rely on it.
- A `string_attribute` policy matches resource and span attributes. It selects data; it does not prove who sent it.
- Before 0.11.0-rc.11 no span carried the flag. `trace_flags` then never kept a trace that held only Wardyn's spans, while a run correlated with a caller's sampled `traceparent` shared the caller's trace and was kept through the caller's own spans.

## OpenTelemetry metrics

- An `otlp_metrics` block in `WARDYN_AUDIT_SINKS` makes each wardynd replica POST its `/metrics` body to `<endpoint>/v1/metrics` as OTLP/HTTP JSON every `interval` (default `60s`, at least `1s`). Off by default. Setup is in [ENV.md](../ENV.md#opentelemetry-metrics-otlp_metrics).
- The block is separate from the `otlp` sink and sends no audit row, so the metrics collector need not receive audit logs.
- The push reads the counters the scrape reads, so the two never count separately. The scrape is unchanged.
- Each series keeps its name and its HELP text as the description; labels become attributes.

| Prometheus type | OTLP metric |
| --- | --- |
| counter | cumulative monotonic sum, starting when wardynd started |
| gauge | gauge |
| summary (`_sum`, `_count`, any `quantile` samples) | summary |
| histogram (`_bucket`, `_sum`, `_count`) | cumulative histogram with the same bucket bounds |

- Five counters carry counts that outlive a wardynd restart, so they are sent with no start time: the four `wardyn_groundtruth_*_total` series and `wardyn_audit_delivery_resets_total`. `wardyn_audit_spool_quarantined_total` is a gauge, so it is sent as one. The four run usage families that come from the database are sent the same way, with no start time.
- The resource is `service.name=wardynd` and `service.instance.id`: the host name, or `<WARDYN_AUDIT_SOURCE>/<host name>` when the source is set. Each replica pushes its own totals under its own id.
- A sample whose value is NaN or infinite, or a line that does not parse, is left out of the push.
- A failed push is logged, counted in `wardyn_otlp_metrics_push_failures_total` and not retried; the next push carries the same running totals. Changes after the last push are not sent at shutdown.

## What a sandbox costs

Each run records the CPU time and the peak memory its sandbox used, on the run (`usage` in [`GET /runs/{id}`](../sdk.md#run-usage)) and in the usage histograms above. `WARDYN_RUN_USAGE=off` takes no readings.

- **What counts:** every container or pod of the run (the agent, extra containers, the proxy and MCP sandboxes), measured from outside the sandbox. Nothing runs in it and nothing it says is read.
- **Definitions:** CPU is cumulative CPU seconds. Memory is the peak working set, usage minus inactive file cache, which is cAdvisor's and the metrics API's definition.
- **Sources** (`source`, derived by Wardyn, never reported by a runner):
  - `cgroup`: an exact CPU counter per container, from the Docker stats API. The peak is the highest complete reading.
  - `metrics_api`: Kubernetes. CPU is integrated from the metrics API's average rate over each window, so a burst shorter than the window is averaged in. After a missed window the next reading adds at most twice the window, or 60 seconds when the window is shorter than 30; a container's first reading adds at most one window. The peak is sampled.
  - `runner`: a remote runner's own report, which a person's own machine can misstate. It is shown and counted, never used to gate or bill.
  - `reserved`: what a macOS VM run **held**, not what it used: its virtual CPUs times its running time, and its configured memory. Treat it as a ceiling, and leave it out of a usage dashboard with `source!="reserved"`.
  - A macOS VM run has no reading until its runner reports one, and counts as unmeasured.
- **Gaps:**
  - Readings are taken every 30 seconds, or slower when a tick runs long (`wardyn_run_usage_tick_seconds`), and once at teardown when the sandbox is stopped normally.
  - A spike between readings is missed, so read the peak as a floor.
  - A run that ended before its first complete reading has no peak: it reads `usage.memory_unmeasured`, and the memory histogram leaves it out.
  - A run that reached `RUNNING` and ended with no reading at all counts once as unmeasured and reads `usage.memory_unmeasured` with no figures.
  - The usage observation, and so `wardyn_run_usage_unmeasured_total` and the histograms, counts runs that reached `RUNNING`. A run that ended before it ran (a held start that failed after it acquired its sandbox) can read `memory_unmeasured` but is not counted.
  - The `run_usage` sweep marks an ended run that holds no reading. It does so once the server has seen that run's substrate answer a read since it started, and has not since heard it cannot report. A read at a run's end counts as much as the tick's.
  - A run observed before then stays without `usage` for good. A later successful read does not backfill it, and it is still counted once as unmeasured.
  - A remote runner's run is marked only by its own end read. If that read failed (offline, unregistered, transport error, timeout), the run keeps no `usage` beyond any earlier reading, and the local substrates' state does not apply to it.
  - CPU between the last reading and the end is missed when no teardown reading was taken: a lost lock, a failed read, or a stop outside the normal end.
  - A run with more than 64 container or pod instances counts the first 64 and reads `usage.partial`.
- **Kata (CC3) on Docker:** the figures are what the runtime reports to the engine; whether they include the VM monitor is not verified.
- **Exact numbers from your own scrape:** `wardyn.run-id` and `wardyn.confinement-class` are on every sandbox container and pod of a run, so your cAdvisor and kube-state-metrics series join to a run or a class without Wardyn. A VM run's disk-prep containers carry the run id and no class. The labels are informational: Wardyn never selects by the class label.
- **Which class a label names:** the `wardyn.confinement-class` object label is the class the sandbox runs under. A Linux, Windows or macOS VM run that named CC1 carries CC3 on every object but its disk-prep containers. The `confinement_class` label on the series above is the class recorded on the run, which a VM run can differ from.

```promql
# Kubernetes, with kube-state-metrics --metric-labels-allowlist=pods=[wardyn.run-id,wardyn.confinement-class]
sum by (label_wardyn_confinement_class) (
  rate(container_cpu_usage_seconds_total{container!=""}[5m])
  * on (namespace, pod) group_left(label_wardyn_confinement_class) kube_pod_labels{label_wardyn_confinement_class!=""}
)
```

## Substrate and sweep health

- `/readyz` answers for the store only, and stays that way. The chart's readinessProbe reads it where `readinessProbe.path` is `/readyz`; the default is `/healthz`.
- A substrate fault that pulled every replica out of the Service would take the console down with them, and the console is the one place the fault is visible.
- A broken substrate and a stalled sweep show instead on two gauges and on one `/setup/status` row, `substrate_health`, which an operator sees and a member does not.

| Row state | Cause | Meaning |
| --- | --- | --- |
| `fail` | `runner_unreachable` | The substrate does not answer from this replica: no reply, a transport error, or the probe's deadline |
| `fail` | `runner_auth` | The substrate refused the control plane: an expired or revoked token (unauthorized), or a missing grant such as a deleted RoleBinding (forbidden) |
| `warn` | `sweep_stale` | A sweep this install runs has gone three of its own intervals without a success |

- The row never blocks the console, and its detail names only the classified state and the stale sweeps, never the text of a substrate error.
- Each background sweep records when it last tried and last finished cleanly.
- A tick that returns an error moves `attempt` but not `success`, and a tick that panics leaves `success` where it was.

Each sweep and its interval:

| `sweep` | Interval | Runs when |
| --- | --- | --- |
| `idle_reaper` | `WARDYN_AUTOSTOP_INTERVAL`, default 1m | A runner exists and the interval is above 0 |
| `terminal_sandbox` | 5m | A runner exists |
| `approval_expiry` | `WARDYN_APPROVAL_EXPIRY_INTERVAL`, default 10m | The interval is above 0. Single rows it could not expire are counted (`wardyn_approval_expiry_row_failures_total`), not a failed tick |
| `run_secret` | 15m | Always, on every replica; only the leader records `success` |
| `credential_expiry` | 24h | Always |
| `recording_retention` | 1h | The recording store can sweep and `WARDYN_RECORDING_RETENTION_DAYS` is above 0 (default 0, off) |
| `run_retention` | 1h | `WARDYN_RUN_HISTORY_RETENTION_DAYS` is above 0 (default 0, off) |
| `run_watcher` | 1m | A runner exists, on every replica; only the leader records `success` |
| `orphaned_build` | 30m | The image builder can sweep orphaned builds |
| `run_output` | 1m | `WARDYN_RUN_OUTPUT_PERSIST` is on (the default): deletes run output past `WARDYN_RUN_OUTPUT_RETENTION_DAYS` and resolves abandoned pending rows. Runs on the sweeper leader; with persistence off the retention delete still runs but is not reported |
| `run_queue` | 10s | Always: ends waiting runs past their wait, fails promoted runs whose start died, and promotes for every pool with waiting runs. Runs on the sweeper leader |
| `run_schedule` | 30s | Always: settles the erasures runs still owe, retries pending cancellations and books the repeating runs that are due. With `WARDYN_SCHEDULED_RUNS` off it books nothing and still does the other two. Runs on the sweeper leader |
| `aws_sso_renewal` | 1m | Always: renews a live run's captured AWS SSO session inside `WARDYN_AWS_SSO_REFRESH_SKEW` of its expiry. Runs on the sweeper leader |
| `egress_list_refresh` | 1m | Always: retires stale list-source credential versions and refreshes each list source whose interval has passed. A source's fetch failure is its own status, not a failed tick. Runs on the sweeper leader |
| `run_usage` | 30s | Always: reads each live run's usage when `WARDYN_RUN_USAGE` is on (the default) and takes the observations of ended runs, counting a run with no reading as unmeasured. Runs on the sweeper leader |
| `workload_recovery` | 30s | Ends the runs a workload replacement owes and retries lapsed workload launches. Status pushes to runners are best effort. A pass that does not finish both has no success. Runs on the sweeper leader once a runner exists |

- Every replica registers every sweep whose condition holds, whichever replica holds the sweeper lock, so a follower notices a stopped leader.
- A sweep whose condition does not hold has no series and can never be stale.
- A sweep with no success on record warns only once three of its intervals have passed since this process started.

Alert on:

- `wardyn_runner_up == 0` on any replica. Each replica probes for itself, so one replica with a bad token or a network fault shows alone.
- `time() - wardyn_sweep_last_tick_seconds{result="success"}` exceeding the sweep's interval from the table, with margin for one missed tick.
- The console row warns at three intervals. A sweep with no `success` sample has not finished a tick yet, so alert on `absent` only after its first three intervals.
- `max(wardyn_egress_list_sources_failing) > 0 for 15m`: a list source keeps failing, and its last good list stays in force. Wardyn ships no alert rules, so configure this one yourself.
- The same gauge absent while `wardyn_store_up` is 1. A stalled refresher shows as a stale `egress_list_refresh` sweep.

## Where a Docker sandbox start spends its time

The Docker runner logs one `sandbox start steps` line at Info for each container sandbox it creates, and for each kept agent it starts again. VM sandboxes log none.

- `op` is `create` or `start`, `run_id` the run, `total_ms` the whole bring-up, and `<step>_ms` each step's milliseconds in the order it ran.
- A create runs `image_check` (with any pull), `arch_check`, `proxy_image`, `network`, `proxy_start`, `seed`, `dns_seed`, `agent_create` and `agent_start`.
- A start runs `network_check`, `proxy_check`, `volume_check`, `bind_check` and `agent_start`.
- `failed_step` names the step that returned an error, `setup` for an error before the first step, or `after_<step>` for one between steps. A failed step's `<step>_ms` ends at the failure, before any undo.

## Per-node sensor health

With the [Kubernetes ground-truth sensor](kubernetes-ground-truth.md) on, each node's sensor sends a `kernel.sensor.ping` that names its node. A node counts as live while its last beat is under 24 hours old.

| Live nodes | `/healthz` `ebpf_groundtruth` |
|---|---|
| No heartbeat on record | `unavailable` |
| 0 or 1 | One verdict from the newest beat of any node, as before per-node health existed. No `sensors[]`, and a node that went silent is not shown |
| 2 or more | The worst live node's state (`degraded`, then `idle`, then `partial`, then `healthy`) and `sensors[]` |

- With two or more live nodes, `sensors[]` has one entry per node: `node`, `state` and `last_heartbeat`. A node silent for 24 hours to 7 days is listed as `gone` and left out of the verdict. After 7 days it is not read.
- A signed-in caller gets `sensors[]`, because node names describe your cluster. An anonymous caller gets the verdict, `last_heartbeat`, `reason` and `missing_kinds`, and no node list.
- The counters never reach `/healthz`. On `/metrics` each `wardyn_groundtruth_*_total` is one series per listed node, `gone` ones included, and each `_live` gauge sums the live nodes. Node names stay behind the operator sign-in.
- A `gone` node keeps its last counts for the 7 days it is listed, so its counter never falls. `node` is empty for the Compose sensor. A scrape that cannot read the node list omits the series.
- When the worst state is not `healthy`, `reason` reads like "1 of 2 node sensors degraded", so an anonymous caller sees a node count only then.
- If the node list cannot be read, the failure is logged. If a heartbeat is on record, `/healthz` reports `degraded` with "Node sensor health could not be read", to anonymous callers too. With no heartbeat on record it reports `unavailable`.
- With 0 or 1 live nodes the verdict comes from the newest node row of the last 7 days. With no such row the sensor's latest heartbeat is read, at most once every 30 seconds per server.
- If that read fails or takes over half a second, `/healthz` reports `unavailable` with "Sensor heartbeat could not be read", to anonymous callers too. `unavailable` with no reason means no heartbeat is on record.
- `healthy` needs fresh heartbeats whose kernel event counts (`observed_total` plus `dropped_unmapped`) rose in the last 15 minutes. A sensor that stops can read `healthy` for up to 15 minutes after its last such heartbeat.
- A fresh heartbeat whose counts last rose over 15 minutes ago reads `idle` with "No new kernel events in the last 15 minutes". Tetragon or its export may have stopped, or the host ran nothing Tetragon exports.
- With no rise on record it reads `idle` with "Whether new kernel events still arrive is not yet known". That is a node's first heartbeat, the first after a gap of over 15 minutes, and any heartbeat with no node row. After upgrading to this version, every sensor reads so until its counts next rise.
- The missing connect kind, `kernel.network.connect`, is listed under `missing_kinds` only while the overall sensor state is `partial`. `degraded` and `idle` take precedence, and `/healthz` then omits `missing_kinds`.
- The check reads event counts alone. If the supported connect hook has recorded connects, the counts cannot show that another hook's connects were dropped. Neither `healthy` nor a `partial` that omits the connect kind proves every connect was recorded.
- The node's row keeps when its counts last rose, so every server reads the same verdict, one that just started included.
- A failed write of a node's row is logged and does not fail the heartbeat.
- With two or more live nodes, a run's recent kernel events are read from the node its newest event came from, and are empty if it has none.

## Why two counters exist beside `wardyn_store_up`

`wardyn_store_up` reads as reachability, not as whether the work succeeds. It scrapes `1` throughout an outage that is 500ing every token-authenticated request.

- `wardyn_auth_failed_suppressed_total` and `wardyn_auth_store_errors_total` cover the authentication path, where a failure otherwise leaves no trace.
- The public path and the internal path (the sandbox's run token and the host sensor's token) feed the same rate limiter and the same suppressed count. A process in a sandbox brute-forcing run tokens shows on this series without being able to flood the append-only log.
- The `auth.fail` row's actor (`wardyn/adminAuth`, `wardyn/internalAuth`, `wardyn/internalAuthGroundtruth` or `wardyn/internalApproval`) tells the two incidents apart.
- Scrape with any Prometheus `authorization` config carrying the admin token.

## Kubernetes: the scrape must clear the NetworkPolicy

- The Helm chart renders a default-deny policy whose only ingress peer is *this namespace*.
- A Prometheus in a `monitoring` namespace is denied before it reaches `/metrics` — a scrape a NetworkPolicy dropped looks exactly like a target that is down.
- `networkPolicy.ingress.from` opens it, but that value replaces the same-namespace default rather than adding to it, so list every peer that must reach wardynd:

```yaml
networkPolicy:
  ingress:
    from:
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: ingress-nginx}
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}
```

[`deploy/helm/wardyn/ci/all-on-values.yaml`](../../deploy/helm/wardyn/ci/all-on-values.yaml) carries exactly that pair, beside the `prometheus.io/scrape` pod annotation it advertises.

## Scraping without a credential: the dedicated listener

For a scraper that sends no bearer token, such as a stock Prometheus reading `prometheus.io/*` pod annotations, set `WARDYN_METRICS_LISTEN` (flag `-metrics-listen`, e.g. `:9464`; [ENV.md](../ENV.md)). It is off by default.

- **What it serves:** `GET /metrics` in plain HTTP with no credential, the same body the gated route answers. Every other method and path is a `404`.
- **Where it may bind:** boot refuses an address equal to `WARDYN_LISTEN`, `WARDYN_INTERNAL_LISTEN`, `WARDYN_SSH_LISTEN` or `WARDYN_UI_SANDBOX_LISTEN`. A bind failure, including an occupied port or malformed address, also refuses boot before background workers and optional gateways start.
- **The console route:** `/metrics` on the console port keeps its operator gate either way, and the chart's ServiceMonitor keeps using it.
- **What a reader learns:** fleet and capacity counts, approval decisions, credential-mint and sign-in-renewal outcomes, and your approval-notification channel ids as labels. No label carries a person, a run id or a secret.
- [`threatmodel/THREAT-MODEL.md`](../../threatmodel/THREAT-MODEL.md) ("The unauthenticated metrics listener") lists every label and its source.

On Kubernetes, set `metrics.listener.enabled=true` in the Helm chart (default port `9464`). The chart then renders:

- a container port named `metrics` that is not on the Service;
- the `prometheus.io/scrape`, `prometheus.io/port` and `prometheus.io/path` pod annotations, where an operator's own `podAnnotations` key wins;
- its own NetworkPolicy ingress rule, admitting pods in the release namespace that are not run pods. `metrics.listener.from` replaces that peer, which a Prometheus in another namespace needs:

```yaml
metrics:
  listener:
    enabled: true
    from:
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}
        podSelector:
          matchLabels: {app.kubernetes.io/name: prometheus}
```

> [!WARNING]
> With `networkPolicy.enabled=false` there is no rule at all, and the port is open to the whole pod network.

Process memory protections (no core dumps, no attaching) are covered in [the boundary page](boundary.md#no-core-dumps-no-attaching).
