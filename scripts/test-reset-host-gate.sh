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
    docker() { case "$*" in *" config") echo "name: compose" ;; esac; }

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
  if grep -q -- '-C .*stop-host' "${calllog}"; then
    got=1
    grep -q 'stop-host STOP_HOST_PID=999999$' "${calllog}" || fail "${name}: the shown PID was not passed: $(cat "${calllog}")"
  fi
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
    docker() {
      echo "docker $*" >> "${calllog}"
      case "$*" in *" config") echo "name: compose" ;; esac
    }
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
    [ "${want}" != named ] || grep -q 'same compose Postgres' "${out}" || fail "${name}: the output does not say the running daemon's database is wiped too: $(cat "${out}")"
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

# run_late NAME CMD WHEN: a host-mode wardynd of this checkout starts while the question waits (WHEN=asked) or while
# compose tears the stack down (WHEN=down). Nothing may be removed in the first case; its pidfile stays in both.
run_late() {
  local name="$1" cmd="$2" when="$3" rc=0
  local calllog="${WORK}/calls-${name}" out="${WORK}/out-${name}" run="${WORK}/home-${name}/.wardyn"
  : > "${calllog}"
  mkdir -p "${run}"
  (
    set -euo pipefail
    HOME="${WORK}/home-${name}"
    kill() { return 0; }
    ps() { echo "${WORK}/fake-repo/bin/wardynd"; }
    make() { echo "make $*" >> "${calllog}"; }
    docker() {
      echo "docker $*" >> "${calllog}"
      case "$*" in
        *" config") echo "name: compose" ;;
        *" down -v"*) [ "${when}" != down ] || echo 999999 > "${run}/host-wardynd.pid" ;;
      esac
    }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    _confirm() { [ "${when}" != asked ] || echo 999999 > "${run}/host-wardynd.pid"; }
    cmd_up() { echo "cmd_up" >> "${calllog}"; }
    REPO_ROOT="${WORK}/fake-repo"
    "${cmd}" < /dev/null
  ) > "${out}" 2>&1 || rc=$?
  [ "${rc}" != 0 ] || fail "${name}: it went on: $(cat "${out}")"
  [ -e "${run}/host-wardynd.pid" ] || fail "${name}: the new daemon's pidfile is gone"
  if [ "${when}" = asked ] && grep -qE ' down |^docker (rm|rmi|network rm)|cmd_up' "${calllog}"; then
    fail "${name}: something was removed: $(cat "${calllog}")"
  fi
  if grep -q 'Clean\.' "${out}"; then fail "${name}: it says Clean: $(cat "${out}")"; fi
  echo "ok  ${name}"
}
run_late "reset-all-stops-when-a-daemon-started-meanwhile" cmd_reset_all asked
run_late "reset-stops-when-a-daemon-started-meanwhile"     cmd_reset     asked
run_late "reset-all-keeps-a-daemon-that-started-later"     cmd_reset_all down

# WARDYN_FORCE_RESET alone confirms the wipe, not the daemon's stop: reset-all removes nothing under it.
for stop_ok in "" 1; do
  name="reset-all-live-daemon-force-stop-${stop_ok:-unset}"
  calllog="${WORK}/calls-${name}" out="${WORK}/out-${name}" run="${WORK}/home-${name}/.wardyn" rc=0
  : > "${calllog}"
  mkdir -p "${run}"; echo 999999 > "${run}/host-wardynd.pid"
  (
    set -euo pipefail
    HOME="${WORK}/home-${name}"
    kill() { return 0; }
    ps() { echo "${WORK}/fake-repo/bin/wardynd"; }
    make() { echo "make $*" >> "${calllog}"; }
    docker() { echo "docker $*" >> "${calllog}"; case "$*" in *" config") echo "name: compose" ;; esac; }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    REPO_ROOT="${WORK}/fake-repo"
    export WARDYN_FORCE_RESET=1 WARDYN_FORCE_STOP_HOST="${stop_ok}"
    cmd_reset_all < /dev/null
  ) > "${out}" 2>&1 || rc=$?
  if [ -z "${stop_ok}" ]; then
    [ "${rc}" = 2 ] || fail "${name}: exit ${rc}, want 2: $(cat "${out}")"
    if grep -qE '^make | down |^docker (rm|rmi|network rm)' "${calllog}"; then fail "${name}: it acted: $(cat "${calllog}")"; fi
    [ -e "${run}/host-wardynd.pid" ] || fail "${name}: the pidfile is gone"
  else
    grep -q 'stop-host STOP_HOST_PID=999999$' "${calllog}" || fail "${name}: the daemon was not stopped: $(cat "${calllog}")"
    grep -q ' down -v' "${calllog}" || fail "${name}: nothing was reset: $(cat "${out}")"
  fi
  echo "ok  ${name}"
done

# run_failed NAME PATTERN KEPT_VOLUME WANT: docker calls matching PATTERN fail, and the volumes stay when KEPT_VOLUME
# is 1. Everything else is still cleaned up, WANT is named at the end, and the exit is not 0.
run_failed() {
  local name="$1" pattern="$2" kept="$3" want="$4" rc=0
  local calllog="${WORK}/calls-${name}" out="${WORK}/out-${name}" run="${WORK}/home-${name}/.wardyn"
  : > "${calllog}"
  mkdir -p "${run}"; echo log > "${run}/host-wardynd.log"
  (
    set -euo pipefail
    HOME="${WORK}/home-${name}"
    # there CALL: what the removal CALL names is still listed, as it was not made yet or fails.
    there() { ! grep -qxF "docker $1" "${calllog}" || grep -qE -- "${pattern}" <<<"$1"; }
    docker() {
      echo "docker $*" >> "${calllog}"
      case "$*" in
        *" config") echo "name: compose" ;;
        "volume ls "*) if [ "${kept}" = 1 ] || ! grep -q ' down -v' "${calllog}"; then echo compose_postgres_data; fi ;;
        "ps -a "*"--filter volume=compose_postgres_data"*) echo box-holding-it ;;
        "ps -a "*"--filter "*) echo c-own ;;
        "ps -a "*)
          if there 'rm -f c-own'; then echo c-own,run; fi
          if there 'rm -f -v pg'; then echo pg,wardyn-test-pg; fi ;;
        "image ls "*) if there 'rmi wardyn/wardynd:local'; then echo wardyn/wardynd:local; fi ;;
      esac
      ! grep -qE -- "${pattern}" <<<"$*"
    }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    export WARDYN_FORCE_RESET=1
    cmd_reset_all --purge-images < /dev/null
  ) > "${out}" 2>&1 || rc=$?
  [ "${rc}" != 0 ] || fail "${name}: reset-all exited 0: $(cat "${out}")"
  grep -qF -- "${want}" <<<"$(sed -n '/INCOMPLETE/,$p' "${out}")" || fail "${name}: the failed step is not named at the end: $(cat "${out}")"
  if grep -q 'Clean\.' "${out}"; then fail "${name}: it says Clean: $(cat "${out}")"; fi
  [ ! -e "${run}/host-wardynd.log" ] || fail "${name}: the cleanup stopped at the failed step"
  echo "ok  ${name}"
}
run_failed "a-failed-compose-down-is-reported"   ' down -v'      1 "compose down failed"
run_failed "a-volume-left-behind-is-reported"    'nothing-fails' 1 "could not remove these volumes, with the data in them: compose_postgres_data"
grep -qF 'compose_postgres_data is used by: box-holding-it' "${WORK}/out-a-volume-left-behind-is-reported" \
  || fail "reset-all does not name the container that holds the volume"

# make reset names it too.
(
  set -euo pipefail
  HOME="${WORK}/home-reset-held"
  docker() { case "$*" in *" config") echo "name: compose" ;; "volume ls "*) echo compose_postgres_data ;; "ps -a --filter volume=compose_postgres_data"*) echo box-holding-it ;; esac; }
  # shellcheck source=/dev/null
  . "${FUNCS}"
  cmd_up() { echo "cmd_up ran"; }
  export WARDYN_FORCE_RESET=1
  cmd_reset < /dev/null
) > "${WORK}/out-reset-held" 2>&1 && fail "reset went on with a volume left: $(cat "${WORK}/out-reset-held")"
grep -qF 'compose_postgres_data is used by: box-holding-it' "${WORK}/out-reset-held" \
  || fail "reset does not name the container that holds the volume: $(cat "${WORK}/out-reset-held")"
if grep -q 'cmd_up ran' "${WORK}/out-reset-held"; then fail "reset started the stack with a volume left"; fi
echo "ok  reset-names-the-container-holding-a-volume"
run_failed "a-sandbox-left-behind-is-reported"   '^rm -f c-own'  0 "sandbox containers"
run_failed "a-test-postgres-left-is-reported"    '^rm -f -v pg'  0 "wardyn-test-pg"
run_failed "an-image-left-behind-is-reported"    '^rmi '         0 "wardyn/wardynd:local"

# One setup or reset at a time: while another process holds the lock, reset and reset-all remove nothing, and a holder
# that was killed leaves nothing to clear. With flock(1) and, as on macOS where there is none, with perl. MODE 444 is a
# lock file this account can read and not write, as one a sudo run left owned by root.
HOLDER=""
trap '[ -z "${HOLDER}" ] || kill -9 "${HOLDER}" 2>/dev/null || true; rm -rf "${WORK}"' EXIT
run_locked() {
  local tool="$1" cmd="$2" mode="${3:-}" name="lock-$1-$2${3:+-mode-$3}"
  local calllog="${WORK}/calls-${name}" out="${WORK}/out-${name}" home="${WORK}/home-${name}"
  mkdir -p "${home}"
  : > "${calllog}"
  if [ -n "${mode}" ]; then
    mkdir -p "${home}/.wardyn"
    : > "${home}/.wardyn/setup.lock"
    chmod "${mode}" "${home}/.wardyn/setup.lock"
  fi
  # shellcheck disable=SC2016 # expanded by the holder, not here
  HOME="${home}" bash -c '
    [ "$2" = flock ] || command() { [ "$*" != "-v flock" ] && builtin command "$@"; }
    . "$1/scripts/lib/common.sh"; wardyn_setup_lock; : > "${HOME}/held"; exec sleep 30' _ "${REPO_ROOT}" "${tool}" &
  HOLDER=$!
  for _ in $(seq 100); do [ ! -e "${home}/held" ] || break; sleep 0.1; done
  [ -e "${home}/held" ] || fail "${name}: the holder never took the lock"
  attempt() {
    (
      set -euo pipefail
      HOME="${home}"
      [ "${tool}" = flock ] || command() { [ "$*" != "-v flock" ] && builtin command "$@"; }
      docker() { echo "docker $*" >> "${calllog}"; case "$*" in *" config") echo "name: compose" ;; esac; }
      # shellcheck source=/dev/null
      . "${FUNCS}"
      cmd_up() { echo "cmd_up" >> "${calllog}"; }
      REPO_ROOT="${WORK}/fake-repo"
      export WARDYN_FORCE_RESET=1
      "${cmd}" < /dev/null
    ) > "${out}" 2>&1
  }
  if attempt; then fail "${name}: it went on while another run held the lock: $(cat "${out}")"; fi
  grep -q 'another Wardyn setup or reset is running' "${out}" || fail "${name}: it did not say why: $(cat "${out}")"
  if grep -qE ' down |^docker (rm|rmi|network rm)|cmd_up' "${calllog}"; then fail "${name}: something was removed: $(cat "${calllog}")"; fi
  kill -9 "${HOLDER}"; wait "${HOLDER}" 2>/dev/null || true; HOLDER=""
  attempt || fail "${name}: a killed run left the lock taken: $(cat "${out}")"
  grep -q ' down -v' "${calllog}" || fail "${name}: nothing was reset once the lock was free"
  echo "ok  ${name}"
}
for tool in flock perl; do
  run_locked "${tool}" cmd_reset
  run_locked "${tool}" cmd_reset_all
  run_locked "${tool}" cmd_reset 444
done

# run_lockless NAME MODE TOOLS: cmd_reset where TOOLS=none hides flock and perl, or the lock file has MODE.
# TOOLS=broken is a flock that fails for another reason than a holder; needs-write is one that, as on NFS, fails on
# a descriptor it cannot write.
run_lockless() {
  local name="$1" mode="$2" tools="$3" rc=0
  local calllog="${WORK}/calls-${name}" out="${WORK}/out-${name}" home="${WORK}/home-${name}"
  mkdir -p "${home}/.wardyn"
  : > "${calllog}"
  if [ -n "${mode}" ]; then : > "${home}/.wardyn/setup.lock"; chmod "${mode}" "${home}/.wardyn/setup.lock"; fi
  (
    set -euo pipefail
    HOME="${home}"
    [ "${tools}" != none ] || command() { case "$*" in "-v flock" | "-v perl") return 1 ;; *) builtin command "$@" ;; esac; }
    [ "${tools}" != broken ] || flock() { return 65; }
    [ "${tools}" != needs-write ] || flock() { echo 2>/dev/null >&9 || return 65; }
    docker() { echo "docker $*" >> "${calllog}"; case "$*" in *" config") echo "name: compose" ;; esac; }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    # As the real cmd_up does, so that a second warning would show.
    cmd_up() { wardyn_setup_lock; echo "cmd_up" >> "${calllog}"; }
    REPO_ROOT="${WORK}/fake-repo"
    export WARDYN_FORCE_RESET=1
    cmd_reset < /dev/null
  ) > "${out}" 2>&1 || rc=$?
  if grep -q 'setup or reset is running' "${out}"; then fail "${name}: it says another run holds the lock: $(cat "${out}")"; fi
  if [ "${tools}" = needs-write ]; then
    [ "${rc}" = 0 ] || fail "${name}: exit ${rc}: $(cat "${out}")"
  elif [ "${tools}" = broken ]; then
    [ "${rc}" != 0 ] || fail "${name}: it went on without the lock: $(cat "${out}")"
    grep -qF 'the lock command failed (exit 65)' "${out}" || fail "${name}: it did not say the lock failed: $(cat "${out}")"
    if grep -qE ' down |cmd_up' "${calllog}"; then fail "${name}: something was removed: $(cat "${calllog}")"; fi
  elif [ "${tools}" = none ]; then
    [ "${rc}" = 0 ] || fail "${name}: exit ${rc}: $(cat "${out}")"
    [ "$(grep -c 'No lock is available' "${out}")" = 1 ] || fail "${name}: it did not warn exactly once: $(cat "${out}")"
    grep -q '^cmd_up$' "${calllog}" || fail "${name}: it did not carry on: $(cat "${out}")"
  else
    [ "${rc}" != 0 ] || fail "${name}: it went on without the lock: $(cat "${out}")"
    grep -qF "cannot open ${home}/.wardyn/setup.lock" "${out}" && grep -q 'owned by root' "${out}" \
      || fail "${name}: it did not name the file and its owner: $(cat "${out}")"
    if grep -qE ' down |cmd_up' "${calllog}"; then fail "${name}: something was removed: $(cat "${calllog}")"; fi
  fi
  echo "ok  ${name}"
}
run_lockless "no-flock-and-no-perl-warns-once-and-carries-on" "" none
run_lockless "a-lock-that-fails-is-not-called-another-run" "" broken
run_lockless "the-lock-file-is-opened-for-writing-when-it-can-be" "" needs-write
if [ "$(id -u)" = 0 ]; then
  echo "skip a-lock-file-that-cannot-be-read-is-named: root reads any file"
else
  run_lockless "a-lock-file-that-cannot-be-read-is-named" 000 all
fi

# The host daemon outlives setup, so it must not inherit the lock: setup.sh's own launch_wardynd, then the lock again.
(
  set -euo pipefail
  export HOME="${WORK}/home-daemon"
  mkdir -p "${HOME}" "${WORK}/daemon-repo/scripts"
  cd "${WORK}/daemon-repo"
  printf '#!/bin/sh\nexec sleep 30\n' > scripts/run-host.sh
  chmod +x scripts/run-host.sh
  # shellcheck source=/dev/null
  . "${REPO_ROOT}/scripts/lib/common.sh"
  wardyn_setup_lock
  curl() { echo 200; }
  LOGFILE="${HOME}/log" PIDFILE="${HOME}/pid" URL=http://localhost:1
  eval "$(awk '/^launch_wardynd\(\) \{/{f=1} f{print} f&&/^\}$/{exit}' "${REPO_ROOT}/scripts/setup.sh")"
  launch_wardynd
)
HOLDER="$(cat "${WORK}/home-daemon/pid")"
kill -0 "${HOLDER}" 2>/dev/null || fail "the stand-in daemon did not start"
# shellcheck disable=SC2016 # expanded by the child
HOME="${WORK}/home-daemon" bash -c '. "$1/scripts/lib/common.sh"; wardyn_setup_lock' _ "${REPO_ROOT}" \
  || fail "the host daemon kept the setup lock after setup ended"
kill "${HOLDER}"; HOLDER=""
echo "ok  the host daemon does not hold the setup lock"

echo "PASS scripts/test-reset-host-gate.sh"
