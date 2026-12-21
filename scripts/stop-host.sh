#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# stop-host.sh <repo-root>: stop the host-mode wardynd that `make setup` started from this checkout.
# The pid comes from ~/.wardyn/host-wardynd.pid. It is signalled only when it is one numeric pid whose
# command line starts with this checkout's launcher (`bash <root>/scripts/run-host.sh`) or binary
# (`<root>/bin/wardynd`), a relative spelling counting only when the process runs in <root>. A pidfile that
# names anything else is stale and is removed without a signal; a process whose owner cannot be read is left
# running, pidfile and all.
set -euo pipefail

root="$(cd "${1:?usage: stop-host.sh <repo-root>}" && pwd -P)"
pidfile="${HOME}/.wardyn/host-wardynd.pid"

pid="$(cat "$pidfile" 2>/dev/null || true)"
if ! [[ "$pid" =~ ^[0-9]+$ ]] || [ "$pid" -le 1 ] || ! kill -0 "$pid" 2>/dev/null; then
  echo "No running host-mode wardynd found (no live PID in ~/.wardyn/host-wardynd.pid)."
  rm -f "$pidfile"
  exit 0
fi

read -r -a words <<<"$(ps -p "$pid" -o args= 2>/dev/null || true)"
w0="${words[0]:-}" w1="${words[1]:-}"
relative=0 match=0
case "$w0" in
  "${root}/bin/wardynd") match=1 ;;
  ./bin/wardynd | bin/wardynd) match=1 relative=1 ;;
  bash | */bash | sh | */sh)
    case "$w1" in
      "${root}/scripts/run-host.sh") match=1 ;;
      ./scripts/run-host.sh | scripts/run-host.sh) match=1 relative=1 ;;
    esac
    ;;
esac

if [ "$match" = 0 ]; then
  echo "PID $pid in ~/.wardyn/host-wardynd.pid is not this checkout's host-mode wardynd; left running, pidfile removed."
  rm -f "$pidfile"
  exit 0
fi

if [ "$relative" = 1 ]; then
  cwd="$(readlink "/proc/${pid}/cwd" 2>/dev/null || lsof -a -d cwd -p "$pid" -Fn 2>/dev/null | sed -n 's/^n//p' || true)"
  if [ -z "$cwd" ]; then
    echo "PID $pid looks like wardynd but its directory cannot be read, so it is not signalled; stop it by hand."
    exit 0
  fi
  if [ "$(cd "$cwd" 2>/dev/null && pwd -P || true)" != "$root" ]; then
    echo "PID $pid is a wardynd of another checkout (${cwd}); left running, pidfile removed."
    rm -f "$pidfile"
    exit 0
  fi
fi

kill "$pid"
rm -f "$pidfile"
echo "Stopped host-mode wardynd (PID $pid)."
