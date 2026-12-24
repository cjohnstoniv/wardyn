# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=sh

# scripts/lib/host-daemon.sh: is the pid in ~/.wardyn/host-wardynd.pid this checkout's host-mode wardynd?
# POSIX sh (scripts/up.sh is /bin/sh).

# host_wardynd_check <repo-root> <pid>: 0 when <pid> is one numeric live pid whose command line starts with
# this checkout's launcher (`bash <root>/scripts/run-host.sh`) or binary (`<root>/bin/wardynd`), a relative
# spelling counting only when the process runs in <root>. 1: no such live process. 2: it looks like wardynd
# but its directory cannot be read. 3: another command. 4: another checkout's wardynd, in HOST_WARDYND_CWD.
host_wardynd_check() {
  HOST_WARDYND_CWD=""
  case "$2" in '' | *[!0-9]*) return 1 ;; esac
  { [ "$2" -gt 1 ] && kill -0 "$2" 2>/dev/null; } || return 1
  _hw_root="$(cd "$1" 2>/dev/null && pwd -P)" || return 3
  _hw_args="$(ps -p "$2" -o args= 2>/dev/null || true)"
  _hw_w0="${_hw_args%% *}"
  _hw_rest="${_hw_args#"${_hw_w0}"}"
  _hw_rest="${_hw_rest# }"
  _hw_w1="${_hw_rest%% *}"
  _hw_relative=0
  case "${_hw_w0}" in
    "${_hw_root}/bin/wardynd") ;;
    ./bin/wardynd | bin/wardynd) _hw_relative=1 ;;
    bash | */bash | sh | */sh)
      case "${_hw_w1}" in
        "${_hw_root}/scripts/run-host.sh") ;;
        ./scripts/run-host.sh | scripts/run-host.sh) _hw_relative=1 ;;
        *) return 3 ;;
      esac
      ;;
    *) return 3 ;;
  esac
  [ "${_hw_relative}" = 1 ] || return 0
  HOST_WARDYND_CWD="$(readlink "/proc/$2/cwd" 2>/dev/null || lsof -a -d cwd -p "$2" -Fn 2>/dev/null | sed -n 's/^n//p' || true)"
  [ -n "${HOST_WARDYND_CWD}" ] || return 2
  [ "$(cd "${HOST_WARDYND_CWD}" 2>/dev/null && pwd -P || true)" = "${_hw_root}" ] || return 4
}

# host_wardynd_running <repo-root> <pid>: true for this checkout's daemon, or one that may be it.
host_wardynd_running() {
  _hw_rc=0
  host_wardynd_check "$1" "$2" || _hw_rc=$?
  [ "${_hw_rc}" = 0 ] || [ "${_hw_rc}" = 2 ]
}
