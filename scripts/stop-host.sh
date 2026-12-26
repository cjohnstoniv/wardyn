#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# stop-host.sh <repo-root> [shown-pid]: stop the host-mode wardynd that `make setup` started from this checkout.
# The pid comes from ~/.wardyn/host-wardynd.pid. It is signalled only when host_wardynd_check
# (scripts/lib/host-daemon.sh) says it is this checkout's daemon. A pidfile that names anything else is stale
# and is removed without a signal. A live wardynd of another checkout, or one whose directory cannot be read, is
# left running with its pidfile, which reset-all reads, and the exit is 1: what follows a stop must not run.
# With shown-pid (the PID a reset asked about), a pidfile that no longer names it signals nothing and exits 1.
# It returns once the daemon has exited, and exits 1 with the pidfile kept when that takes over 90 s: what follows
# a stop must not run beside a daemon that is still shutting down.
set -euo pipefail

root="$(cd "${1:?usage: stop-host.sh <repo-root> [shown-pid]}" && pwd -P)"
# shellcheck source=scripts/lib/host-daemon.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/host-daemon.sh"
pidfile="${HOME}/.wardyn/host-wardynd.pid"

pid="$(cat "$pidfile" 2>/dev/null || true)"
if [ -n "${2:-}" ] && [ "$pid" != "$2" ]; then
  echo "The host-mode wardynd is no longer PID $2 (the pidfile now names ${pid:-no process}), so nothing was stopped. Run this again." >&2
  exit 1
fi
rc=0
host_wardynd_check "$root" "$pid" || rc=$?
case "$rc" in
  1)
    echo "No running host-mode wardynd found (no live PID in ~/.wardyn/host-wardynd.pid)."
    rm -f "$pidfile"
    exit 0
    ;;
  2)
    echo "PID $pid looks like wardynd but its directory cannot be read, so it is not signalled; stop it by hand." >&2
    exit 1
    ;;
  3)
    echo "PID $pid in ~/.wardyn/host-wardynd.pid is not this checkout's host-mode wardynd; left running, pidfile removed."
    rm -f "$pidfile"
    exit 0
    ;;
  4)
    echo "PID $pid is a wardynd of another checkout; left running. Stop it with \`make stop-host\` in ${HOST_WARDYND_CWD}." >&2
    exit 1
    ;;
esac

kill "$pid"
# 90 s: past the 85 s grace wardynd's own shutdown budgets need (deploy/compose stop_grace_period).
for _ in $(seq 900); do
  kill -0 "$pid" 2>/dev/null || break
  sleep 0.1
done
if kill -0 "$pid" 2>/dev/null; then
  echo "wardynd (PID $pid) is still shutting down after 90 seconds, so its pidfile is kept. Wait for it to exit, then run this again." >&2
  exit 1
fi
# Another daemon may have written its own PID meanwhile.
[ "$(cat "$pidfile" 2>/dev/null || true)" != "$pid" ] || rm -f "$pidfile"
echo "Stopped host-mode wardynd (PID $pid)."
