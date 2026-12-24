#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Regression test for W29-S1-6: `make reset` (scripts/up.sh's cmd_reset) must
# NOT silently stop a live host-mode wardynd off the SAME WARDYN_FORCE_RESET=1
# flag that headlessly confirms the (unrelated) compose-volume wipe.
# docs/TRY-IT.md promises reset "does not touch a host-mode daemon" — before
# this fix, `WARDYN_FORCE_RESET=1 make reset` broke that promise by reusing
# the one _confirm gate (keyed on WARDYN_FORCE_RESET) for BOTH prompts, so the
# headless wipe-confirmation silently auto-answered the host-stop prompt too.
#
# Sources the REAL cmd_reset (minus its dispatch tail) with make/kill/docker
# stubbed, and asserts:
#   - WARDYN_FORCE_RESET=1 alone, non-interactive: stop-host is NOT invoked.
#   - WARDYN_FORCE_RESET=1 + WARDYN_FORCE_STOP_HOST=1: stop-host IS invoked.
#   - another checkout's live daemon: reset and reset-all name its checkout and keep its pidfile and log, and
#     reset-all removes nothing at all; a stale pidfile stops neither.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
UP_SH="${REPO_ROOT}/scripts/up.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# Strip the dispatch tail so sourcing defines functions only — it must not
# immediately run a cmd_* the way `scripts/up.sh` invoked directly would.
FUNCS="${WORK}/up_functions.sh"
sed '/^# ── dispatch/,$d' "${UP_SH}" > "${FUNCS}"

mkdir -p "${WORK}/fake-repo"

# run_case NAME force_reset force_stop_host want_stop_host_called [command line of the pidfile's process]
run_case() {
  local name="$1" force_reset="$2" force_stop_host="$3" want="$4"
  local args="${5:-${WORK}/fake-repo/bin/wardynd}"
  local calllog="${WORK}/calls-${name}"
  : > "${calllog}"

  (
    set -euo pipefail
    HOME="${WORK}/home-${name}"
    mkdir -p "${HOME}/.wardyn"
    # The PID content is irrelevant — kill() below is stubbed to always report
    # "alive" so cmd_reset always reaches the host-stop branch under test.
    echo 999999 > "${HOME}/.wardyn/host-wardynd.pid"

    # Stub the effectful commands BEFORE sourcing: `make`/`docker` must never
    # really run; `kill -0` must report the fake PID as live without one.
    kill() { return 0; }
    ps() { echo "${args}"; }
    make() { echo "make $*" >> "${calllog}"; }
    docker() { :; }

    # shellcheck source=/dev/null
    . "${FUNCS}"
    # cmd_up (via `compose down -v && cmd_up`) would otherwise build/launch
    # the real stack — override AFTER sourcing so it isn't clobbered by the
    # real definition FUNCS just loaded.
    cmd_up() { echo "cmd_up" >> "${calllog}"; }
    REPO_ROOT="${WORK}/fake-repo"

    export WARDYN_FORCE_RESET="${force_reset}"
    if [ -n "${force_stop_host}" ]; then
      export WARDYN_FORCE_STOP_HOST="${force_stop_host}"
    else
      unset WARDYN_FORCE_STOP_HOST 2>/dev/null || true
    fi

    cmd_reset < /dev/null
  )

  local got=0
  grep -q -- '-C .*stop-host' "${calllog}" && got=1
  if [ "${got}" != "${want}" ]; then
    fail "${name}: stop-host called=${got}, want ${want} — calls were: $(cat "${calllog}")"
  fi
  echo "ok  ${name}"
}

run_case "force-reset-only-must-not-stop-host"       1 ""  0
run_case "force-reset-plus-force-stop-host-does-stop" 1 "1" 1
run_case "stale-pidfile-naming-another-command-is-no-daemon" 1 "1" 0 "sleep 300"

# run_other NAME CMD PIDFILE_COMMAND CWD want(named|refused|clean): cmd_reset or cmd_reset_all with the
# pidfile's process running PIDFILE_COMMAND in CWD ("" = unreadable).
run_other() {
  local name="$1" cmd="$2" args="$3" cwd="$4" want="$5" rc=0
  local calllog="${WORK}/calls-${name}" out="${WORK}/out-${name}" run="${WORK}/home-${name}/.wardyn"
  : > "${calllog}"
  mkdir -p "${run}"
  echo 999999 > "${run}/host-wardynd.pid"
  echo "its log" > "${run}/host-wardynd.log"
  (
    set -euo pipefail
    HOME="${WORK}/home-${name}"
    kill() { return 0; }
    ps() { echo "${args}"; }
    readlink() { [ -n "${cwd}" ] && echo "${cwd}"; }
    lsof() { return 1; }
    make() { echo "make $*" >> "${calllog}"; }
    docker() { echo "docker $*" >> "${calllog}"; }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    cmd_up() { echo "cmd_up" >> "${calllog}"; }
    REPO_ROOT="${WORK}/fake-repo"
    export WARDYN_FORCE_RESET=1 WARDYN_FORCE_STOP_HOST=1
    "${cmd}" < /dev/null
  ) > "${out}" 2>&1 || rc=$?

  if grep -q '^make ' "${calllog}"; then fail "${name}: stop-host was called: $(cat "${calllog}")"; fi
  if [ "${want}" = clean ]; then
    [ "${rc}" = 0 ] || fail "${name}: exit ${rc}: $(cat "${out}")"
    [ ! -e "${run}/host-wardynd.pid" ] || fail "${name}: the stale pidfile was kept"
    grep -q 'no live PID' "${out}" || fail "${name}: a stale pidfile counted as a daemon: $(cat "${out}")"
  else
    [ -e "${run}/host-wardynd.pid" ] && [ -e "${run}/host-wardynd.log" ] || fail "${name}: the live daemon's pidfile or log is gone"
    [ -z "${cwd}" ] || grep -qF "another checkout (${cwd})" "${out}" || fail "${name}: the output does not say whose daemon it is: $(cat "${out}")"
  fi
  if [ "${want}" = refused ]; then
    [ "${rc}" != 0 ] || fail "${name}: reset-all went on"
    if grep -qE ' down | rm |^docker rmi' "${calllog}"; then fail "${name}: reset-all removed something: $(cat "${calllog}")"; fi
  elif [ "${rc}" != 0 ]; then
    fail "${name}: exit ${rc}: $(cat "${out}")"
  fi
  echo "ok  ${name}"
}

mkdir -p "${WORK}/other-repo"
run_other "reset-names-another-checkouts-daemon"      cmd_reset     ./bin/wardynd "${WORK}/other-repo" named
run_other "reset-all-refuses-another-checkouts-daemon" cmd_reset_all ./bin/wardynd "${WORK}/other-repo" refused
run_other "reset-all-refuses-a-daemon-it-cannot-place" cmd_reset_all ./bin/wardynd "" refused
run_other "reset-all-clears-a-stale-pidfile"          cmd_reset_all "sleep 300" "${WORK}/other-repo" clean

echo "PASS scripts/test-reset-host-gate.sh"
