#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# stop-host.sh <repo-root>: stop the host-mode wardynd that `make setup` started from this checkout.
# The pid comes from ~/.wardyn/host-wardynd.pid. It is signalled only when host_wardynd_check
# (scripts/lib/host-daemon.sh) says it is this checkout's daemon. A pidfile that names anything else is stale
# and is removed without a signal; a process whose owner cannot be read is left running, pidfile and all.
set -euo pipefail

root="$(cd "${1:?usage: stop-host.sh <repo-root>}" && pwd -P)"
# shellcheck source=scripts/lib/host-daemon.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib/host-daemon.sh"
pidfile="${HOME}/.wardyn/host-wardynd.pid"

pid="$(cat "$pidfile" 2>/dev/null || true)"
rc=0
host_wardynd_check "$root" "$pid" || rc=$?
case "$rc" in
  1)
    echo "No running host-mode wardynd found (no live PID in ~/.wardyn/host-wardynd.pid)."
    rm -f "$pidfile"
    exit 0
    ;;
  2)
    echo "PID $pid looks like wardynd but its directory cannot be read, so it is not signalled; stop it by hand."
    exit 0
    ;;
  3)
    echo "PID $pid in ~/.wardyn/host-wardynd.pid is not this checkout's host-mode wardynd; left running, pidfile removed."
    rm -f "$pidfile"
    exit 0
    ;;
  4)
    echo "PID $pid is a wardynd of another checkout (${HOST_WARDYND_CWD}); left running, pidfile removed."
    rm -f "$pidfile"
    exit 0
    ;;
esac

kill "$pid"
rm -f "$pidfile"
echo "Stopped host-mode wardynd (PID $pid)."
