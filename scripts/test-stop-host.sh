#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Regression test for scripts/stop-host.sh (`make stop-host`). Every process it signals is one this test
# started; the unrelated ones rename their own argv with exec -a. The "wardynd" binary is a copy of perl placed
# at <checkout>/bin/wardynd: a multi-call coreutils sleep refuses to run under another name. Asserts that a stale
# pidfile never gets an unrelated process killed, even one whose arguments mention wardynd or run-host.sh,
# and that this checkout's launcher and binary are stopped.
set -euo pipefail

SRC="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(cd "$(mktemp -d)" && pwd -P)"
PIDS=()
cleanup() { local p; for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null || true; done; rm -rf "$WORK"; }
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

SLEEP="$(command -v sleep)"
for r in repo other; do
  mkdir -p "$WORK/$r/bin" "$WORK/$r/scripts"
  cp "$(command -v perl)" "$WORK/$r/bin/wardynd"
done
printf '%s\n' '#!/usr/bin/env bash' 'sleep 300 & trap "kill $!; exit 0" TERM' 'wait' > "$WORK/repo/scripts/run-host.sh"
chmod +x "$WORK/repo/scripts/run-host.sh"
export HOME="$WORK/home"; mkdir -p "$HOME/.wardyn"
PIDFILE="$HOME/.wardyn/host-wardynd.pid"

# run [exit [shown-pid]]: the exit stop-host.sh must have, 0 by default.
run() { local rc=0; "$SRC/scripts/stop-host.sh" "$WORK/repo" ${2:+"$2"} >"$WORK/out" 2>&1 || rc=$?; [ "$rc" = "${1:-0}" ] || fail "stop-host.sh exited $rc, want ${1:-0}: $(cat "$WORK/out")"; }
start() { "$@" & PIDS+=("$!"); LAST="$!"; sleep 0.3; alive "$LAST" || fail "the test process $* did not start"; }
alive() { kill -0 "$1" 2>/dev/null; }
# name -> pidfile content (the pid), the command, expected: left | stopped
check() {
  local name="$1" want="$2" content="$3"; shift 3
  printf '%s\n' "$content" > "$PIDFILE"
  run
  if [ "$want" = left ]; then alive "$LAST" || fail "$name: the process was signalled"
  else ! alive "$LAST" || fail "$name: stop-host.sh returned before the process exited"; fi
  [ "$want" = stopped ] && [ -e "$PIDFILE" ] && fail "$name: the pidfile is still there"
  echo "ok   $name"
}

start bash -c 'exec -a "sleep 300 cmd/wardynd/main.go" perl -e "sleep 300"'
check "an editor-like command naming wardynd in an argument is left alone" left "$LAST"
start bash -c 'exec -a "bash ./scripts/run-host.sh.bak" perl -e "sleep 300"'
check "a bash with another script is left alone" left "$LAST"
cd "$WORK/other"; start ./bin/wardynd -e 'sleep 300'; cd "$SRC"
echo "$LAST" > "$PIDFILE"; run 1
alive "$LAST" || fail "another checkout's wardynd was signalled"
[ "$(cat "$PIDFILE")" = "$LAST" ] || fail "another checkout's live wardynd lost its pidfile, so reset-all cannot see it"
grep -qF "$WORK/other" "$WORK/out" || fail "the checkout to stop it in is not named: $(cat "$WORK/out")"
echo "ok   another checkout's wardynd keeps running and keeps its pidfile, and the stop fails"
start "$SLEEP" 300
check "a pidfile with more than one number signals nothing" left "$LAST extra"
check "a non-numeric pidfile signals nothing" left "abc"
start "$WORK/repo/bin/wardynd" -e 'sleep 300'
check "this checkout's binary, spelled absolute, is stopped" stopped "$LAST"
cd "$WORK/repo"; start ./bin/wardynd -e 'sleep 300'; cd "$SRC"
check "this checkout's binary, spelled relative, is stopped" stopped "$LAST"
cd "$WORK/repo"; start ./scripts/run-host.sh; cd "$SRC"
check "this checkout's launcher is stopped" stopped "$LAST"
# A reset passes the PID it showed. Another daemon of this checkout in the pidfile is not that one.
start "$WORK/repo/bin/wardynd" -e 'sleep 300'
echo "$LAST" > "$PIDFILE"; run 1 1234567
alive "$LAST" || fail "a daemon other than the one shown was signalled"
[ "$(cat "$PIDFILE")" = "$LAST" ] || fail "the other daemon lost its pidfile"
run 0 "$LAST"
! alive "$LAST" || fail "the daemon that was shown was not stopped"
echo "ok   only the shown PID is stopped"
# A daemon that takes a while to shut down is waited for; the fake sleep makes the 90 s limit pass at once.
start "$WORK/repo/bin/wardynd" -e '$SIG{TERM}=sub{select(undef,undef,undef,1); exit 0}; sleep 300'
check "a slow shutdown is waited for" stopped "$LAST"
start "$WORK/repo/bin/wardynd" -e '$SIG{TERM}="IGNORE"; sleep 300'
echo "$LAST" > "$PIDFILE"
mkdir -p "$WORK/fast"; printf '#!/bin/sh\nexit 0\n' > "$WORK/fast/sleep"; chmod +x "$WORK/fast/sleep"
PATH="$WORK/fast:$PATH" run 1
alive "$LAST" || fail "a daemon that ignores TERM is gone"
[ "$(cat "$PIDFILE")" = "$LAST" ] || fail "a daemon that is still running lost its pidfile"
grep -q 'still shutting down' "$WORK/out" || fail "a daemon that did not exit: $(cat "$WORK/out")"
kill -9 "$LAST"
echo "ok   a daemon that does not exit fails the stop and keeps its pidfile"
rm -f "$PIDFILE"; run
grep -q "No running host-mode wardynd found" "$WORK/out" || fail "no pidfile: wrong message"
echo "ok   no pidfile"
echo "PASS scripts/test-stop-host.sh"
