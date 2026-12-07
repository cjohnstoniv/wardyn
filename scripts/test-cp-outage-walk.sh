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

echo "PASS: scripts/test-cp-outage-walk.sh"
