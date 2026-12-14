#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-cp-outage-walk.sh — the outage walk's own bookkeeping, without a cluster: a fetch counts only when the
# tunnel opened, the endpoint answered and curl exited 0; and a probe that finishes after its limit is too late.
#
# Daemon-free, network-free: FETCH_OK, fetch_window and until_true are lifted from scripts/cp-outage-walk.sh.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "FAIL: $*" >&2; exit 1; }

eval "$(sed -n '/^FETCH_OK=/p; /^fetch_window() {/,/^}/p; /^until_true() {/,/^}/p; /^PROBE_SLACK=/p; /^fetch_after() {/,/^}/p' "$ROOT/scripts/cp-outage-walk.sh")"
declare -F fetch_window >/dev/null || fail "scripts/cp-outage-walk.sh has no fetch_window"
declare -F fetch_after >/dev/null || fail "scripts/cp-outage-walk.sh has no fetch_after"
declare -F until_true >/dev/null || fail "scripts/cp-outage-walk.sh has no until_true"
[ -n "${FETCH_OK:-}" ] || fail "scripts/cp-outage-walk.sh has no FETCH_OK"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# A CONNECT that opened and a transfer that then failed is not a success; a full fetch is.
printf '%s\n' '100 200 000 28' '101 200 200 0' >"$WORK/log"
got="$(fetch_window "$WORK/log" 100 101)"
case "$got" in "2 1 "*) ;; *) fail "a tunnel that opened and a transfer that failed: want '2 1 ...' (one success), got '$got'" ;; esac

# An answer that is not a success is a failure, whatever curl's exit.
printf '%s\n' '102 200 503 0' >"$WORK/log"
got="$(fetch_window "$WORK/log" 102 102)"
case "$got" in "1 1 "*) ;; *) fail "a 503 behind an open tunnel: want '1 1 ...', got '$got'" ;; esac

# fetch_after FROM=1000 TO=1060: an empty log (a failed collection), a log of other lines, a log that stops early
# with ten attempts, and one with a hole are not covered; a log across the whole window is, with or without a success.
gen() { awk -v a="$1" -v b="$2" -v r="$3" 'BEGIN { for (t = a; t <= b; t++) print t, r }'; }
: >"$WORK/missing"
got="$(fetch_after "$WORK/missing" 1000 1060)"
[ "$got" = "0 0 0" ] || fail "an empty log: want '0 0 0', got '$got'"
gen 900 1000 "200 200 0" >"$WORK/stale"
got="$(fetch_after "$WORK/stale" 1000 1060)"
[ "$got" = "0 0 0" ] || fail "a stale log: want '0 0 0', got '$got'"
{ gen 1001 1010 "200 000 28"; printf '%s\n' '1011 garbage' '1012 200'; } >"$WORK/early"
got="$(fetch_after "$WORK/early" 1000 1060)"
[ "$got" = "10 0 0" ] || fail "ten attempts then a stop (and two malformed lines): want '10 0 0', got '$got'"
{ gen 1001 1020 "200 000 28"; gen 1050 1060 "200 000 28"; } >"$WORK/hole"
got="$(fetch_after "$WORK/hole" 1000 1060)"
[ "$got" = "31 0 0" ] || fail "a 30 s hole in the window: want '31 0 0', got '$got'"
gen 1001 1060 "200 000 28" >"$WORK/nosuccess"
got="$(fetch_after "$WORK/nosuccess" 1000 1060)"
[ "$got" = "60 0 1" ] || fail "a full window, nothing got through: want '60 0 1', got '$got'"
{ gen 1001 1030 "200 000 28"; gen 1031 1060 "200 200 0"; } >"$WORK/success"
got="$(fetch_after "$WORK/success" 1000 1060)"
[ "$got" = "60 30 1" ] || fail "a full window with fetches succeeding: want '60 30 1', got '$got'"

# Lines stamped after TO are not in the window: probes that go on after the window's end change nothing.
{ gen 1001 1060 "200 000 28"; gen 1061 1200 "200 200 0"; } >"$WORK/after"
got="$(fetch_after "$WORK/after" 1000 1060)"
[ "$got" = "60 0 1" ] || fail "lines after the window's end: want '60 0 1', got '$got'"

# A probe that starts inside the limit and ends past it is too late.
slow() { sleep 2; }
if until_true 1 slow >/dev/null; then fail "until_true 1 slow: a probe that ended after the limit still counted as success"; fi

# A probe that succeeds at once prints how long it took: 0, or 1 when the clock's second ticks between the two reads.
got="$(until_true 3 true)"
case "$got" in 0 | 1) ;; *) fail "until_true 3 true: want 0 or 1, got '$got'" ;; esac

# t_recovered: an unattended server run that rode the outage out unmarked passes; one kept as lost fails on its missing
# run.token.recover row, its lost_reason and its run.lost row. BACK is 148 s ago, so a missing row is judged in 2 s.
eval "$(sed -n '/^recover_row() {/p; /^t_recovered() {/,/^}/p; /^proxy_replaced() {/p' "$ROOT/scripts/cp-outage-walk.sh")"
declare -F t_recovered >/dev/null || fail "scripts/cp-outage-walk.sh has no t_recovered"
declare -F proxy_replaced >/dev/null || fail "scripts/cp-outage-walk.sh has no proxy_replaced"
docker() { echo "docker called: $*" >&2; return 1; } # every docker read below is stubbed; none may reach the engine
audit_n() { case "$1" in *run.token.recover*) echo "$RECOVER_N" ;; *run.lost*) echo "$LOST_N" ;; *) echo 0 ;; esac; }
run_field() { case "$2" in .state) echo RUNNING ;; .lost_reason) echo "$LOST_REASON" ;; esac; }
running() { true; }
psql1() { echo identity.recover:outage_window_pending run.lost:outage; }
proxy_logs() { printf '%s\n' 'x asking to recover it' 'y' 'z asking to recover it'; }
verdicts() { (pass() { echo pass; }; fail() { echo FAIL; }; t_recovered T r 1000 "$(($(date +%s) - 148))") | sort | uniq -c | tr -s ' ' | tr '\n' ';'; }
got="$(RECOVER_N=1 LOST_N=0 LOST_REASON='' verdicts)"
[ "$got" = " 4 pass;" ] || fail "t_recovered on a run that recovered unmarked: want 4 passes, got '$got'"
got="$(RECOVER_N=0 LOST_N=1 LOST_REASON=outage verdicts)"
[ "$got" = " 3 FAIL; 1 pass;" ] || fail "t_recovered on a run kept as lost: want 3 fails and 1 pass, got '$got'"
# Its miss names the refusals and how often the proxy began asking to recover.
got="$( (pass() { :; }; fail() { echo "$*"; }; RECOVER_N=0 LOST_N=0 LOST_REASON='' t_recovered T r 1000 "$(($(date +%s) - 148))") )"
case "$got" in *"identity.recover:outage_window_pending"*"began asking to recover 2 time(s)"*) ;;
  *) fail "t_recovered's miss: want the refusal reasons and the ask count, got '$got'" ;; esac

# proxy_replaced: T12's live revive passes only when a different proxy container runs after it.
proxy_id() { echo "$NEW_ID"; }
NEW_ID=b proxy_replaced r a || fail "proxy_replaced: a new running proxy container did not count as replaced"
! NEW_ID=a proxy_replaced r a || fail "proxy_replaced: the same proxy container counted as replaced"
! NEW_ID='' proxy_replaced r a || fail "proxy_replaced: no running proxy counted as replaced"
grep -q 'until_true 120 proxy_replaced "${run_u}" "${old_proxy}"' "$ROOT/scripts/cp-outage-walk.sh" \
  || fail "T12 does not wait for its revive to replace the proxy it captured before the revive"

# compose_setup exports a persistent WARDYN_AGE_KEY before it brings the organisation up: under compose's ephemeral
# default, wardynd refuses to start again once it holds secrets, and T6 and T4 restart it.
awk '/^compose_setup\(\) \{/ { f = 1 } f && /^  export WARDYN_AGE_KEY$/ { k = NR } f && /^  org_up / { u = NR }
  f && /^}/ { exit } END { exit !(k && u && k < u) }' "$ROOT/scripts/cp-outage-walk.sh" \
  || fail "compose_setup does not export WARDYN_AGE_KEY before org_up"

# T8's lone dead proxy on the server's Docker ends on one run.reconcile row and no run.lost row (the lapse sweep holds a
# headless server run only in an outage); T6 waits out the proxy's 15 minute renewal for the lease stamp to move; and the
# weekly leg waits for the runner to dial back in after Postgres before its first runner run.
walk="$ROOT/scripts/cp-outage-walk.sh"
grep -q "action = 'run.reconcile' AND data->>'to' = 'FAILED'" "$walk" || fail "T8 does not look for the run.reconcile row that ends the run"
grep -q "action = 'run.lost'\")\"" "$walk" || fail "T8 does not check that the run has no run.lost row"
! grep -q "data->>'kept' = 'false'" "$walk" || fail "T8 still waits for a kept=false run.lost row, which a lone dead proxy does not write"
[ "$(sed -n 's/^T6_RENEW_WAIT=//p' "$walk")" -ge 960 ] || fail "T6_RENEW_WAIT is under the proxy's 15 minute renewal interval plus a retry"
awk '/^weekly_leg\(\) \{/ { f = 1 } f && /until_true 120 runner_online/ { o = NR } f && /start_run r "/ { r = NR } f && /^}/ { exit }
  END { exit !(o && r && o < r) }' "$walk" || fail "the weekly leg starts a runner run before it waits for the runner to be online"

echo "PASS: scripts/test-cp-outage-walk.sh"
