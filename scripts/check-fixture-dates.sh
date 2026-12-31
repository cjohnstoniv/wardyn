#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# check-fixture-dates.sh — a literal future date in a fixture is a future date
# only until it isn't (#210). FAILS when a test/spec file holds more literal
# dates than its grandfathered count below; a file not listed may hold none.
# A date the test compares against the clock belongs in a clock-relative
# value instead: aheadByHours (ui/src/app/lib/test-clock.ts) in TS,
# time.Now().Add(d) or an injected clock in Go.
#
# What counts as a literal date:
#   - a date-time, YYYY-MM-DDTHH:MM with or without seconds, any year;
#   - a bare date opening a string literal ("2026-01-02", '…' or `…`) whose
#     year is this year or later. An earlier year is always past, so it cannot
#     expire. The cut-off moves with the calendar, so a file's count only ever
#     falls: the gate never goes red on its own on 1 January.
#   - time.Date(YYYY, ... in Go, or new Date(YYYY, ... / Date.UTC(YYYY, ... in
#     TS, whose year is this year or later. This is the usual way to write a
#     fixture time — a YYYY-MM-DD string never appears on that line, so the
#     rule above misses it.
# Never counted: Go's reference layout 2006-01-02T15:04 (a format string, not a
# point in time) and Go's zero time 0001-01-01T00:00 ("unset").
#
# The counts below are what each file held when this gate landed; the literals
# in them are display/passthrough data, never compared against now. Adding a
# literal of that kind to a listed file means raising its count in the same
# change. Lowering a count is always fine. Run via `make lint`.
set -euo pipefail
cd "$(dirname "$0")/.."

YEAR="$(date -u +%Y)"
PATTERN="[\"'\`]?[0-9]{4}-[0-9]{2}-[0-9]{2}(T[0-9]{2}:[0-9]{2})?"
CTOR_PATTERN="(time\.Date|new Date|Date\.UTC)\([0-9]{4},"

# literal_dates FILE — prints each literal date in FILE that counts, as LINE:DATE.
literal_dates() {
  {
    grep -noE "${PATTERN}" "$1" || true
    grep -noE "${CTOR_PATTERN}" "$1" || true
  } | awk -v year="${YEAR}" '{
    i = index($0, ":"); line = substr($0, 1, i - 1); tok = substr($0, i + 1)
    if (tok ~ /^(time\.Date|new Date|Date\.UTC)\(/) {
      y = tok; sub(/^[^(]*\(/, "", y); sub(/,.*/, "", y)
      if (y + 0 >= year) print line ":" tok
      next
    }
    quoted = tok ~ /^["'"'"'`]/
    if (quoted) tok = substr(tok, 2)
    if (tok ~ /T/) {
      if (tok !~ /^(2006-01-02T15:04|0001-01-01T00:00)/) print line ":" tok
    } else if (quoted && substr(tok, 1, 4) + 0 >= year) {
      print line ":" tok
    }
  }' | sort -t: -k1,1n
}

declare -A ALLOWLIST=(
  ["cmd/wardyn-toolgate/main_test.go"]=1 # passthrough only: a date in a held call's text, never compared to the clock
  ["internal/yamlstrict/yamlstrict_test.go"]=2 # passthrough only: how a YAML date decodes, never compared to the clock
  ["internal/api/service_identity_sponsors_held_test.go"]=3 # golden only: a fixed instant and its JSON in the base-hash pin, never compared to the clock
  ["internal/api/runner_inventory_peer_test.go"]=1 # injected clock only: srv.cfg.Now answers this instant and the check times are set from it, never compared to the wall clock
  ["ui/src/app/components/screens/run-detail/policy-tab.runner-walls.test.tsx"]=2 # passthrough only: the run row's created_at and updated_at, never compared to the clock
  ["ui/src/app/components/screens/walls/scrub.test.tsx"]=1 # label only: a beat's t keys its column and shows as the paused time (scrub.tsx), never compared to the clock
  ["ui/src/app/components/screens/walls/canvas/citadel-build.test.ts"]=2 # ordering and label only: created_at orders the runs (org-model.ts) and as_of keys the snapshot, never compared to the clock
  ["ui/src/app/components/screens/walls/citadel-hud.test.tsx"]=2 # ordering and label only: created_at orders the runs (org-model.ts) and as_of keys the snapshot, never compared to the clock
  ["ui/src/app/components/screens/walls/canvas/scale-build.test.ts"]=1 # passthrough only: a beat's t, carried into the scene, never compared to the clock
  ["internal/api/uigateway_record_test.go"]=1 # injected clock only: srv.cfg.Now starts here and steps a second per call, never compared to the wall clock
  ["internal/api/auditspool_spool_id_test.go"]=2 # passthrough only: the time in a spool line, replayed as given, never compared to the clock
  ["internal/recording/rfb_test.go"]=4 # injected clock only: the recorder's clock starts here and the test advances it, never compared to the wall clock
  ["internal/api/drive_place_fence_test.go"]=6 # injected clock and passthrough only: gaClock and f.now are the fence's own clock, and BackendStart is a backend row's start echoed back, never compared to the wall clock
  ["internal/egress/proxy/git_broker_policy_window_test.go"]=1 # passthrough only: the minted token's expires_at in a canned broker answer, never compared to the clock
  ["cmd/wardyn-runnerd/proxy_image_wait_test.go"]=1 # passthrough only: status.json's next-try time, echoed in the stage detail, never compared to the clock
  ["internal/auditreceipt/statement_test.go"]=3 # passthrough only: a checkpoint statement's signed_at, compared as bytes, never compared to the clock
  ["internal/auditreceipt/verify_test.go"]=2 # passthrough only: checkpoint statements' signed_at, signed or parsed as given, never compared to the clock
  ["internal/api/audit_receipt_test.go"]=1 # passthrough only: a checkpoint statement's signed_at, signed as given, never compared to the clock
  ["cmd/wardyn/audit_receipt_cmd_test.go"]=2 # passthrough only: a checkpoint statement's signed_at and a served key's created_at, signed or printed as given, never compared to the clock
  ["pkg/client/audit_receipt_test.go"]=1 # passthrough only: a served key's created_at, decoded as given, never compared to the clock
  ["internal/egress/proxy/kube_restart_test.go"]=3 # passthrough only: kubectl's restartedAt annotation value, matched as bytes in the patch body, never compared to the clock
  ["internal/types/kube_call_test.go"]=6 # passthrough only: kubectl's restartedAt annotation values, hashed as bytes into a call key, never compared to the clock
  ["cmd/wardyn-runnerd/doctor_folders_test.go"]=3 # passthrough only: the edit record's read time and the tools record's tried time, printed in the stage detail, never compared to the clock
  ["cmd/wardyn-runnerd/doctor_folders_unix_test.go"]=2 # passthrough only: the base manifest's created time copied into the edit record, never compared to the clock
  ["internal/api/runner_retirement_pg_test.go"]=4 # passthrough only: computer folder records' seed and back times, stored as given, never compared to the clock
  ["internal/store/store_runner_retirement_pg_test.go"]=6 # passthrough only: computer folder records' seed, back and given-up times, stored as given; the keep reads given_up_at's JSON type only, never compares it to the clock
  ["cmd/wardyn/secret_test.go"]=8 # passthrough only: the --valid-until date typed in, sent as RFC 3339 UTC and printed beside a name by list, never compared to the clock
  ["internal/api/provider_service_grant_rotation_pg_test.go"]=1 # passthrough only: a staged client-secret end date, stored and read back as given, never compared to the clock
  ["internal/api/secrets_valid_until_test.go"]=6 # passthrough and injected clock only: dates PUT, listed or refused as given, and the grading test passes its own now, never compared to the wall clock
  ["internal/api/setup_class_canary_test.go"]=4 # passthrough only: a canary check's At time, printed in the row detail, never compared to the clock
  ["internal/notify/service_token_test.go"]=4 # injected clock only: the expiry and the now passed to the payload builder are both fixed, so days_left never reads the wall clock
  ["pkg/client/client_test.go"]=3 # passthrough only: a shared secret's valid_until, sent in UTC and decoded as given, never compared to the clock
  ["cmd/wardyn/run_forward_reconnect_test.go"]=1 # injected instants only: base anchors the deadlines judgeForwardReport is given, never compared to the wall clock
  ["internal/api/guest_sensor_test.go"]=7 # passthrough only: the silence report's since, echoed into the audit row and checked for presence, never compared to the clock
  ["internal/api/run_usage_test.go"]=2 # passthrough only: a usage sample's sampled_at, stored and echoed back as given, never compared to the clock
  ["internal/audit/sinks/otlp_trace_call_test.go"]=1 # injected instants only: the call's start, from which every span time is offset, never compared to the wall clock
  ["internal/audit/sinks/otlp_trace_fixes_test.go"]=11 # passthrough only: call row start and end times converted to span nanos (including out-of-range ones), never compared to the clock
  ["internal/audit/sinks/redact_test.go"]=2 # passthrough only: an event's time and the same time in the golden JSON, never compared to the clock
  ["internal/egress/activity_test.go"]=1 # injected instants only: the activity clock's start, never compared to the wall clock
  ["internal/egress/call_end_test.go"]=2 # injected instants only: callNow is the call's own clock and started_at is its offset echo, never compared to the wall clock
  ["internal/egress/call_span_test.go"]=1 # injected instants only: the span's start, from which the test steps, never compared to the wall clock
  ["internal/egress/proxy/guest_sensor_test.go"]=2 # injected clock and passthrough only: guestClock starts here, and a canned audit row's time is parsed as given, never compared to the wall clock
  ["internal/egress/proxy/trace_core_test.go"]=2 # passthrough only: a request's Time and the same time in the golden JSON, never compared to the clock
  ["internal/identity/recovery_seal_test.go"]=1 # passthrough only: an opaque sealed answer's expires_at, compared as bytes after opening, never compared to the clock
  ["internal/runner/offline/contain_durable_test.go"]=1 # passthrough only: a containment request file's requested_at, never compared to the clock
  ["ui/src/app/components/screens/drives/drives-screen.test.tsx"]=1 # passthrough only: the drive version a mocked 409 names and the retry sends back
  ["ui/src/app/lib/api/core.errenvelope.test.ts"]=1 # passthrough only: the drive version an error answer carries
  ["ui/src/app/components/screens/runs.test.tsx"]=1 # faked clock only: vi.setSystemTime puts the test a minute before midnight
  ["ui/src/app/components/screens/new-run-flow/launch/name-run-dialog-schedule.test.tsx"]=7 # vi.setSystemTime and the chosen start it is about to pass, a created schedule's next_at in a mocked answer, never compared to the clock, the fixed Date.now values the weekly line is read at, and the first starts mocked 409s name
  ["ui/src/app/lib/api/run-schedules.test.ts"]=5 # ordering only: rows' next_at sorted against each other, never compared to the clock
  ["ui/src/app/lib/api/service-identities.test.ts"]=2 # passthrough only: revoked_at on filler rows in a paged list, never compared to the clock
  ["ui/src/app/components/screens/approvals-mcp-call.test.tsx"]=2 # passthrough only: a wire row's requested_at and decided_at, decoded as given, never compared to the clock
  ["internal/auditsign/keyring_test.go"]=8 # injected clock only: the keyring's key times start at t0 and the refused documents' created_at and replaced_at are parsed as given, never compared to the wall clock
  ["internal/modelusage/usage_test.go"]=1 # passthrough only: the created_at of a documented Ollama response, which the parser ignores
  ["cmd/wardyn-runnerd/doctor_status_test.go"]=2 # passthrough only: status.json's last-error time, echoed in the stage detail, never compared to the clock
  ["ui/src/app/components/screens/run-detail/run-lifetime-banner.test.tsx"]=1 # fake clock only: the fixed-clock cases set the system time to this instant with vi.setSystemTime, so the cap is compared to it, never to the wall clock
  ["ui/src/app/components/screens/run-detail/service-panel.test.tsx"]=2 # injected clock only: the panel is rendered at a fixed now and a lease end, both passed in, never compared to the wall clock
  ["ui/src/app/components/wardyn/copy/run-service.test.ts"]=5 # injected clock only: agoText and serviceBadge read a fixed now passed in, never the wall clock
  ["ui/src/app/components/screens/approvals-lists.test.tsx"]=4 # display only: two decided rows' requested and decided times
  ["ui/src/app/components/screens/permissions.test.tsx"]=1 # display only: a deactivated person's deactivated_at
  ["ui/e2e/desktop-files-review.spec.ts"]=1 # injected clock only: the page clock is fixed at this instant and the rows' times are set from it, never compared to the wall clock
  ["ui/src/app/components/screens/run-detail/widgets/identity-computer-folder.test.tsx"]=2 # display only: a give-up deadline rendered in three time zones, never compared to the clock
  ["ui/e2e/recording-level.spec.ts"]=4 # passthrough only: stubbed audit rows and a recording's started_at, rendered as given, never compared to the clock
  ["ui/src/app/components/screens/run-detail/recording-tab.level.test.tsx"]=28 # passthrough only: audit rows' time, a gap's start/end, a playback's started_at (also in the failed action-feed case) and the stopped-at time read from it, never compared to the clock
  ["cmd/wardyn-aws-sso/main_test.go"]=2
  ["cmd/wardyn/commands_test.go"]=10 # the last four: the policy updated_at sent back verbatim as expected_updated_at and compared to the same literal, never to the clock
  ["cmd/wardyn/runner_limits_test.go"]=2 # display only: runner list prints LastSeenAt as given, never compared to the clock
  ["cmd/wardyn/drive_test.go"]=1 # passthrough only: the member drive list's created_at, never compared to the clock
  ["cmd/wardyn/people_test.go"]=3 # display only: personDay formats LastSignedInAt, never compared to the clock
  ["cmd/wardyn/folder_test.go"]=3 # display only: a bring-back's back.at, printed as a local time, never compared to the clock
  ["cmd/wardyn/policyio_test.go"]=3 # passthrough only: dates in a policy file, never compared to the clock
  ["cmd/wardyn/siteconfig_test.go"]=4
  ["cmd/wardynd/login_stamp_test.go"]=1
  ["cmd/wardynd/rekey_test.go"]=1
  # ar-l1.2's partition tests: the 2200-01-01 sentinel is a far-future bound passed through as data,
  # never compared against the clock.
  ["internal/api/audit_partition_export_test.go"]=1
  ["internal/db/audit_partition_digest_pg_test.go"]=1
  ["internal/store/auditpartition_pg_test.go"]=1
  # ar-l1.6's retention tab test: the partition bounds and the pending date are display data the
  # table renders in the packet's own wording ("3 Oct 2026", "Oct 2026"), asserted as literal
  # strings so the canon wording is pinned. Nothing compares them against the clock. +2: the
  # Not-started row's bounds; its state comes from the fixture, not the date.
  ["ui/src/app/components/screens/audit-retention.test.tsx"]=18 # +3: three ISO literals in the drop-dialog tests (the mid-day cutover and its partition bound, and the midnight cutover); display data, never compared to the clock
  ["ui/e2e/audit-retention.spec.ts"]=1 # the mid-day cutoff the drop question must print exactly; display data, never compared to the clock
  ["cmd/wardyn-runnerd/macos_vm_bases_failed_test.go"]=1 # injected clock only: the base ledger's clock starts here and the test reads it back, never compared to the wall clock
  ["cmd/wardyn-tetragon-ingest/gvisor_test.go"]=3 # passthrough only: docker inspect's started-at text parsed as given (the year is checked), never compared to the clock
  ["cmd/wardyn/audit_receipt_hybrid_cmd_test.go"]=2 # passthrough only: the created time a key is minted with and a checkpoint statement's signed_at, signed or printed as given, never compared to the clock
  ["internal/api/audit_receipt_hybrid_test.go"]=1 # passthrough only: the created time a key is minted with, served back as given, never compared to the clock
  ["internal/auditreceipt/hybrid_test.go"]=1 # passthrough only: an endorsement's endorsed_at, signed as given, never compared to the clock
  ["internal/egress/proxy/push_forge_ruleset_test.go"]=1 # injected instants only: the cache read's time, from which every freshness check is offset, never compared to the wall clock
  ["ui/src/app/components/screens/runners/remote-runner-drawer.test.tsx"]=2 # passthrough only: the runner fixture's created_at and updated_at, never compared to the clock
  ["internal/api/access_test.go"]=1
  ["internal/api/ado_entra_test.go"]=1
  ["internal/api/auth_failed_coalesce_test.go"]=1
  ["internal/api/devices_bounds_test.go"]=1
  ["internal/api/directory_search_test.go"]=1
  ["internal/api/fixtures_awssso_test.go"]=1
  ["internal/api/harnesscred_supersede_test.go"]=1
  ["internal/api/modelaccess_member_redaction_test.go"]=2
  ["internal/api/modelaccess_test.go"]=1
  ["internal/api/runs_bedrock_ssoinject_test.go"]=3
  ["internal/api/setup_checks_test.go"]=1
  ["internal/api/setup_onboarding_test.go"]=8
  ["internal/api/setup_status_scope_failclosed_test.go"]=1
  ["internal/api/setup_test.go"]=2
  ["internal/db/appclock_test.go"]=3
  ["internal/egress/egress_test.go"]=1
  ["internal/egress/proxy/llm_unavailable_detail_test.go"]=3
  ["internal/egress/proxy/tool_rules_test.go"]=1
  ["internal/notify/render_test.go"]=1 # display only: the golden body prints RequestedAt, never compared to the clock
  ["internal/runner/k8s/drives_test.go"]=2
  ["internal/types/types_test.go"]=1
  ["pkg/client/client_more_test.go"]=4 # passthrough only: an SSH key's created_at, a device token's expires_at and the policy updated_at sent back as expected_updated_at, each compared to the same literal, never to the clock
  ["test/adofake/adofake_test.go"]=3
  ["ui/e2e/drives.spec.ts"]=3
  ["ui/e2e/people-access.spec.ts"]=10
  ["ui/e2e/permissions.spec.ts"]=1
  ["ui/e2e/record-loop.spec.ts"]=4
  ["ui/e2e/recording.spec.ts"]=2
  ["ui/e2e/workspace-egress-tiers.spec.ts"]=3
  # #195-b: every ui/src file above this line was converted to test-clock-relative
  # values (aheadByHours) and dropped out of this allowlist entirely (0 literal
  # dates left). These three keep a literal because it is genuinely
  # display-only passthrough (never compared to the clock — see the
  # "// passthrough, never compared to the clock" notes at each site): an
  # older daemon's opaque `action` sentence rendered verbatim, with no
  # `deadline` field for the client to parse or grade. model-access-banner.
  # test.tsx's count of 2 also includes one match that isn't data at all: a
  # code comment (line 147) that names the OLD literal in prose, explaining
  # why the test below it now uses aheadByHours instead — matched by this
  # script's regex incidentally, same as any other date-shaped text.
  ["ui/src/app/components/wardyn/model-access-banner.test.tsx"]=2
  ["ui/src/app/lib/model-access.test.ts"]=5
  # #1425: the run policy view fixture's created_at/updated_at and a restart
  # change's `at` are display data rendered into the tab (S-21 prints the
  # restart date); nothing compares them against the clock.
  ["ui/src/app/components/screens/run-detail/policy-tab.test.tsx"]=3
  ["ui/src/app/components/screens/run-detail/policy-tab.summary.test.tsx"]=2 # passthrough: the run row's created_at and updated_at, copied with the split (#195)
  # 0.8.6 W4: a run output's captured_at is printed as a clock time ("Captured
  # 14:02") or decoded and passed through (the CLI's --json), and a key-domain
  # assignment's set_at is passed through and never rendered; nothing compares
  # either against the clock.
  ["cmd/wardyn/run_output_test.go"]=1
  ["ui/e2e/run-output.spec.ts"]=1
  ["ui/src/app/components/screens/run-detail/output-tab.test.tsx"]=1
  ["ui/src/app/components/screens/run-detail/output-tab.interactive.test.tsx"]=1 # passthrough: the same run row timestamp, copied with the split (#195)
  ["ui/src/app/components/screens/credentials-key-domains.test.tsx"]=2
  # #1649: the governance profile fixture's created_at/updated_at are passthrough
  # data on the Runner credentials tab; nothing renders or compares them.
  ["ui/src/app/components/screens/governance/governance-delivery-tab.test.tsx"]=2
  # #1508 C4: migration 0167's keep-an-existing-row test seeds a fixed created_at and checks it is kept;
  # nothing compares it against the clock.
  ["internal/db/service_attach_restriction_pg_test.go"]=1
  # Q-c: a queued run's queued_at is a fixed instant the CLI prints back (and its deadline from it);
  # nothing compares it against the clock.
  ["cmd/wardyn/run_inspect_test.go"]=1
  ["cmd/wardyn/run_queue_wait_test.go"]=1
  # The approved runner design's own command-line frame: `use-policy get` prints the policy's time verbatim
  # ("revision 9, updated 2026-10-09T14:02:11Z"), and both tests hold the CLI to that line. Never compared to the clock.
  ["cmd/wardyn/runner_design_lines_test.go"]=1
  ["cmd/wardyn/runner_pool_use_policy_test.go"]=2
  # New Run Launched: the wait/elapsed words are computed from a fixed reference instant passed in as now;
  # nothing reads the real clock.
  ["ui/src/app/components/screens/new-run-flow/launch/launched-model.test.ts"]=1
  # The Azure DevOps expiring-days test pins the fake clock to one fixed instant, so it never reads the
  # real date.
  ["ui/src/app/components/screens/settings/ado-pat-panel.test.tsx"]=1
  # Invitations and service identities: a fixed instant that is wire passthrough (CLI table rows, the account
  # lists) or the frozen clock the token dialog and the copy formatters are tested against; nothing reads the real clock.
  ["cmd/wardyn/service_identity_test.go"]=1
  # The pinned kill receipt: a fixed id and time carried into the event unchanged and compared for equality only;
  # nothing reads the real clock.
  ["internal/api/portal_kill_guard_test.go"]=2
  # The drive delete fence backfill: a created_at in the year 2100 stands for a database clock set back, so the
  # backfill must mark the row whatever its stored time says; the migration reads no clock against it.
  ["internal/db/drive_delete_fence_migration_pg_test.go"]=2
  ["ui/src/app/components/screens/settings/token-dialog.test.tsx"]=1
  ["ui/src/app/components/screens/settings/your-account-screen.test.tsx"]=2
  ["ui/src/app/components/wardyn/copy/service-tokens.test.ts"]=4
  # #541 fix review: connectionRowCopy's C5 (expiring) test pins a LITERAL
  # expected string for absoluteTime's clock-time rendering, deliberately not
  # a recomputation through absoluteTime itself (that would let the
  # implementation and the test drift in lockstep and still pass) — so the
  # fixed deadline is genuinely display/passthrough data, never compared
  # against the clock (connectionRowCopy does no expiry math of its own).
  ["ui/src/app/lib/model-connections.test.ts"]=1
  # credentials.test.tsx's aliceRow fixture (added_at/last_used_at): passthrough
  # display data only, rendered through relativeTime/absoluteTime — no
  # assertion compares the rendered string against the clock, so the literal
  # dates themselves never go stale.
  ["ui/src/app/components/screens/credentials.test.tsx"]=2
  # 0.8.6 W2a: the seed of an injected fake clock (sweep health, substrate
  # health), never compared against the wall clock; the audit-partition tests'
  # '2200-01-01' high-water mark, which only has to sit after every partition
  # bound; and a mocked workspace's created_at/updated_at, rendered, never graded.
  ["cmd/wardynd/sweep_health_test.go"]=5
  ["internal/api/substrate_health_test.go"]=2
  ["internal/sweephealth/sweephealth_test.go"]=2
  ["internal/api/audit_partition_export_test.go"]=1
  ["internal/db/audit_partition_digest_pg_test.go"]=1
  ["internal/store/auditpartition_pg_test.go"]=1
  ["ui/e2e/governed-admin.spec.ts"]=2
  # 0.8.6 W3: the directory fake stamps CreatedAt and a listing row's
  # LastSignInAt with a fixed instant that is only echoed into the JSON body;
  # the hourly test's t0 seeds an injected fake clock, never the wall clock.
  ["internal/api/people_keydomains_fake_test.go"]=2
  ["internal/notify/worker_unit_test.go"]=1
  ["internal/store/workspaces_order_pg_test.go"]=1 # passthrough: one shared created_at so only the id tie-break orders the list
  ["ui/src/app/components/screens/new-run-flow/steps/shape/seed-loaders.test.ts"]=1 # passthrough: a launch intent's created_at, never compared to the clock
  ["ui/src/app/components/screens/templates/rename-template-dialog.test.tsx"]=1 # display only: a template's updated_at
  ["ui/src/app/components/screens/templates/templates-screen.test.tsx"]=1 # display only: a template's updated_at
  ["ui/src/app/components/screens/policies.test.tsx"]=7 # passthrough only: the updated_at the editor opened with, sent back verbatim as expected_updated_at and compared to the same literal, never to the clock
  ["ui/src/app/lib/api/policies.test.ts"]=3 # passthrough only: the updated_at sent back verbatim as expected_updated_at and compared to the same literal, never to the clock
  ["internal/api/policies_requirements_test.go"]=2 # passthrough only: expected_updated_at in a request body, never compared to the clock
  ["internal/api/policies_update_conflict_test.go"]=1 # passthrough only: expected_updated_at in a request body, never compared to the clock
  # 0.10 W4d: the scheduled-runs (SCHED), kept and team drive (KEEP, TEAM) and runner-health (RDIAG-B) tests. Each date is a fixed
  # instant passed in as the clock (NOW, now) or stubbed row data the code under test only echoes or compares to that
  # injected clock; none is compared to the wall clock.
  ["internal/api/run_schedule_test.go"]=37
  ["internal/store/store_runner_health_pg_test.go"]=1
  ["ui/e2e/runs-scheduled.spec.ts"]=3
  ["ui/e2e/team-drives.spec.ts"]=1
  ["ui/src/app/components/screens/new-run-flow/draft/draft-reducer.test.ts"]=1
  ["ui/src/app/components/screens/new-run-flow/draft/intent-to-wire.test.ts"]=2
  # Repeating schedules: next-slot and first-start math on an injected clock (NOW, or the now each helper is given),
  # and next_at/due_at/paused.at values the screens only format in a zone; nothing reads the wall clock.
  ["ui/src/app/components/screens/new-run-flow/draft/launch-start.test.ts"]=23 # injected clock only: every call passes NOW or a fixed now, and the server's first start as an argument, so past/far/first-start never read the wall clock
  ["ui/src/app/components/screens/new-run-flow/launch/review-with-launch-schedule.test.tsx"]=1 # passthrough only: the created schedule's next_at in the stubbed reply, never rendered or compared to the clock
  ["ui/src/app/components/screens/schedules.test.tsx"]=8 # display only: next_at, due_at and paused.at formatted in the schedule's zone, never compared to the clock
  ["internal/api/run_schedule_repeat_test.go"]=16 # injected clock only: nextOccurrence and firstSlot take the instant as an argument, and the weekday-moved create runs on a fixed Config.Now and names its first start; the start_at one is a body refused for carrying the field, never parsed
  ["ui/src/app/components/screens/new-run-flow/launch/refusal-text.test.ts"]=2
  ["ui/src/app/components/screens/new-run-flow/steps/run/run-step.schedule.test.tsx"]=1
  ["ui/src/app/components/screens/run-detail-summary-header.lifecycle.test.tsx"]=1
  ["ui/src/app/components/screens/runs/run-row.test.tsx"]=3 # display only: a scheduled start and two end times, rendered as absolute dates, never compared to the clock
  ["ui/src/app/components/screens/runs/runs-model.test.ts"]=1
  ["ui/src/app/components/screens/runs/scheduled-state.test.ts"]=3
  ["ui/src/app/lib/schedule.test.ts"]=50
  # 0.10 W4f: SESS-M12's signedInUntil tests pass a fixed instant in as the clock (now) and compare only to it.
  ["ui/src/app/lib/session-continuity-copy.test.ts"]=3 # injected clock only: signedInUntil(at, now), never compared to the wall clock
  # 0.10 MAC26: a sample AppKit stderr line whose timestamp is log text the prepare.log readers skip, never a time.
  ["cmd/wardyn-runnerd/macos_vm_status_test.go"]=1
  # 0.10 DESK-PLAYER: a recorded desktop's started_at and the chain check's from bound, fixed instants the replay and
  # the range read only echo or offset from; audit rows' time is passthrough (partitions key on recorded_at). None is
  # compared to the wall clock.
  ["internal/api/recording_chain_test.go"]=8
  ["internal/store/auditchain_range_pg_test.go"]=1
  ["ui/e2e/desktop-replay.spec.ts"]=1
  ["ui/src/app/lib/desktop-replay-timeline.test.ts"]=1
  # 0.11 WATERMARK: the same recorded desktop started_at and audit row time, passthrough to the replay and its
  # watermark; neither is compared to the wall clock.
  ["ui/e2e/desktop-watermark.spec.ts"]=1
  ["ui/src/app/components/screens/run-detail/desktop-replay-watermark.test.tsx"]=2
  # A macOS base's created_at and edited_at: the age and edit tests pass a fixed instant in as the clock (statusNow,
  # Now, macOSBaseLimit.Now) and compare only to it; the runnerwire tests only encode and decode them.
  ["cmd/wardyn-runnerd/macos_vm_age_test.go"]=9
  ["cmd/wardyn-runnerd/macos_vm_edit_test.go"]=2
  ["internal/api/run_macos_vm_age_test.go"]=1
  ["internal/macvm/edit_test.go"]=1
  ["internal/runnerwire/macvm_base_age_test.go"]=2
  # A derived base's created_at: echoed from its manifest to the caps, and a pool's oldest copy picked among
  # literals; the picked-base age test passes a fixed now in as the clock.
  ["cmd/wardyn-runnerd/macos_vm_bases_test.go"]=2
  ["internal/api/run_macos_base_test.go"]=4
  ["internal/runnerwire/macvm_edit_test.go"]=2
  # A kept machine's created_at, expiry and last stop: the machines list prints them as written, and the row test
  # compares the printed date and time to those literals; the conformance self-test passes a fixed now in as the clock.
  ["cmd/wardyn-runnerd/macos_vm_machines_test.go"]=5
  ["test/conformance/macvm/kept_test.go"]=1
  # The Command Line Tools retry: a fixed instant starts the injected clock (cltClock), and a tools record's
  # TriedAt is compared only to instants derived from it (tried.Add, t0.Add), never to the wall clock.
  ["cmd/wardyn-runnerd/macos_vm_clt_test.go"]=8
  ["internal/macvm/tools_test.go"]=2
  ["pkg/client/governance_review_test.go"]=10 # passthrough only: approval, impact and live-run times decoded as given, never compared to the clock
  ["cmd/wardyn/governance_review_test.go"]=10 # passthrough only: proposal, expiry and approval times decoded and printed as given, never compared to the clock
  ["internal/api/run_clone_status_test.go"]=1 # the fixture's injected clock: the server reads it through cfg.Now, never the wall clock
  ["internal/api/run_policy_as_value_test.go"]=1 # passthrough only: the epoch audit row times are offset from, shown as given
  ["ui/src/app/lib/api/runs.test.ts"]=4 # passthrough only: paused_at on a PAUSED answer is mapped back as given, never compared to the clock
)

fail=0
# Without :(glob) magic a `*` in a git pathspec crosses `/`, so these reach
# every depth. (`ui/e2e/**/*.spec.ts` needs a subdirectory and skips every
# top-level spec.)
while IFS= read -r f; do
  found="$(literal_dates "$f")"
  n=0
  [[ -n "${found}" ]] && n="$(wc -l <<<"${found}")"
  allowed="${ALLOWLIST[$f]:-0}"
  if [[ "${n}" -gt "${allowed}" ]]; then
    echo "FAIL: ${f} holds ${n} literal date(s), ${allowed} allowed. Compare against the clock through aheadByHours (ui/src/app/lib/test-clock.ts) or time.Now().Add(d) in Go; a date that is only display/passthrough data may stay literal if you raise this file's count in scripts/check-fixture-dates.sh:" >&2
    sed "s#^#  ${f}:#" <<<"${found}" >&2
    fail=1
  fi
done < <(git ls-files '*_test.go' 'ui/src/*.test.ts' 'ui/src/*.test.tsx' 'ui/e2e/*.spec.ts')

if [[ "${fail}" -eq 0 ]]; then
  echo "OK: no test/spec file holds more literal dates than scripts/check-fixture-dates.sh allows"
fi
exit "${fail}"
