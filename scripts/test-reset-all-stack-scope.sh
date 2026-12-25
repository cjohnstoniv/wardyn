#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Regression test (#2220): reset-all reaps the sandbox containers and per-run networks of ITS OWN
# stack only. Every wardynd or runnerd on a daemon stamps wardyn.managed=true, so the old label-only
# selector also removed a second stack's live sandboxes (WARDYN_NS=job-a, an e2e backend, a laptop
# runnerd). Since 0.9.4 each object names its deployment (the control-plane network); one that names
# another is kept and listed, one with no such label predates that and is reaped as before.
#
# It also removes nothing that was not shown: a question docker does not answer is not "absent". Before the removal it
# stops the reset, and after one it makes the reset incomplete; what changed while the question waited stops it too.
#
# Daemon-free: sources the real cmd_reset_all with docker/make stubbed, like test-reset-network-ns.sh.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

FUNCS="${WORK}/up_functions.sh"
sed '/^# ── dispatch/,$d' "${REPO_ROOT}/scripts/up.sh" > "${FUNCS}"

# run_case NAME NS OWN FOREIGN [--dry-run]: the stubbed daemon holds an unlabelled sandbox, one
# labelled OWN and one labelled FOREIGN, with the same three per-run networks.
run_case() {
  local name="$1" ns="$2" own="$3" foreign="$4" dry="${5:-}"
  local calllog="${WORK}/docker-${name}" out="${WORK}/out-${name}"
  : > "${calllog}"
  (
    set -euo pipefail
    HOME="${WORK}/home-${name}"; mkdir -p "${HOME}/.wardyn"
    docker() {
      echo "docker $*" >> "${calllog}"
      case "$*" in
        *" config") echo "name: compose" ;;
        "ps -a "*"--filter "*) printf 'c-old \nc-own %s\nc-other %s\n' "${own}" "${foreign}" ;;
        "network ls "*"--filter "*) printf 'n-old \nn-own %s\nn-other %s\n' "${own}" "${foreign}" ;;
      esac
    }
    make() { echo "make $*" >> "${calllog}"; }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    if [ -n "${ns}" ]; then export WARDYN_NS="${ns}"; else unset WARDYN_NS; fi
    export WARDYN_FORCE_RESET=1
    cmd_reset_all ${dry} < /dev/null
  ) > "${out}" 2>&1 || fail "${name}: cmd_reset_all exited non-zero: $(cat "${out}")"
  grep -q '\[present\] live per-run sandbox containers: 2 ' "${out}" \
    || fail "${name}: the manifest does not count exactly this stack's 2 sandbox containers: $(grep 'sandbox containers' "${out}")"
  grep -q '\[present\] per-run internal networks: 2 ' "${out}" \
    || fail "${name}: the manifest does not count exactly this stack's 2 per-run networks: $(grep 'internal networks' "${out}")"
  grep -q '\[keep\].*OTHER Wardyn stacks.*: 2 ' "${out}" \
    || fail "${name}: the other stack's objects are not listed [keep]: $(cat "${out}")"
  [ -n "${dry}" ] && return 0
  grep -qx 'docker rm -f c-old c-own' "${calllog}" \
    || fail "${name}: reset-all did not remove exactly c-old and c-own: $(grep 'docker rm' "${calllog}")"
  grep -qx 'docker network rm n-old n-own' "${calllog}" \
    || fail "${name}: reset-all did not remove exactly n-old and n-own: $(grep 'docker network rm' "${calllog}")"
  if grep -qE 'c-other|n-other' <(grep -E 'docker (rm|network rm)' "${calllog}"); then
    fail "${name}: reset-all removed the other stack's sandbox: $(grep -E 'c-other|n-other' "${calllog}")"
  fi
}

run_case ns-job-a job-a job-a-internal wardyn-internal
run_case ns-job-a-dry job-a job-a-internal wardyn-internal --dry-run
run_case default "" wardyn-internal job-a-internal

# WARDYN_NS set only in deploy/compose/.env, where compose reads it, names this stack too; the environment wins over it.
# A copy of the scripts runs with a docker that only answers.
repo="${WORK}/repo"; mkdir -p "${repo}/deploy/compose" "${repo}/internal/version" "${WORK}/bin" "${WORK}/home-env"
cp -R "${REPO_ROOT}/scripts" "${repo}/scripts"
echo 'export WARDYN_NS="job-b" # the second stack' > "${repo}/deploy/compose/.env"
echo 'const Version = "0.0.0"' > "${repo}/internal/version/version.go"
cat > "${WORK}/bin/docker" <<'EOS'
#!/bin/sh
case "$*" in
  *" config") echo "name: compose"; echo "${WARDYN_NS-nothing}" > "${HOME}/compose-ns" ;;
  *"--filter "*) ;;
  "network ls "*) printf 'n1,wardyn-internal\nn2,job-b-internal\nn3,job-c-internal\n' ;;
  "volume ls "*) printf 'wardyn-recordings\njob-b-recordings\njob-c-recordings\n' ;;
esac
EOS
chmod +x "${WORK}/bin/docker"
manifest() { env -u WARDYN_NS "$@" HOME="${WORK}/home-env" PATH="${WORK}/bin:${PATH}" "${repo}/scripts/up.sh" reset-all --dry-run < /dev/null 2>&1; }
out="$(manifest)" || fail "env-file: reset-all --dry-run failed: ${out}"
grep -q 'docker network job-b-internal ' <<<"${out}" || fail "env-file: reset-all does not use the WARDYN_NS of .env: ${out}"
grep -q 'job-b-recordings' <<<"${out}" || fail "env-file: reset-all does not name the .env stack's recordings volume: ${out}"
if grep -q 'wardyn-internal' <<<"${out}"; then fail "env-file: reset-all names the default stack: ${out}"; fi
# Given to compose by name, so an .env that changes later cannot point the removal at another stack.
[ "$(cat "${WORK}/home-env/compose-ns")" = job-b ] || fail "env-file: compose was left to read WARDYN_NS itself"
out="$(manifest WARDYN_NS=job-c)" || fail "env-file: reset-all --dry-run failed: ${out}"
grep -q 'docker network job-c-internal ' <<<"${out}" || fail "env-file: .env won over the environment: ${out}"

# run_lost NAME CMD WHEN PATTERN WANT [CHANGE]: a daemon with one volume, sandbox and per-run network, kept as files.
# From WHEN on (start, asked, or the docker call that matches it, which then fails too unless it is compose down) every
# docker call matching PATTERN fails; it answers again at the question and at compose down. CHANGE is a file that
# appears while the question waits. WANT: nothing = refused with everything still there; clean; else what the
# INCOMPLETE list at the end names.
run_lost() {
  local name="$1" cmd="$2" when="$3" pattern="$4" want="$5" change="${6:-}" rc=0
  local d="${WORK}/lost-${name}" out="${WORK}/out-${name}" calllog="${WORK}/docker-${name}"
  mkdir -p "${d}/volume" "${d}/box" "${d}/net" "${d}/.wardyn"
  touch "${d}/volume/compose_postgres_data" "${d}/box/c-own" "${d}/net/n-own"
  case "${name}" in
    test-pg-*) touch "${d}/pg-old" ;;
    control-net-*) touch "${d}/net/wardyn-internal" ;;
  esac
  : > "${calllog}"
  if [ "${when}" = start ]; then touch "${d}/lost"; fi
  (
    set -euo pipefail
    HOME="${d}"
    docker() {
      echo "docker $*" >> "${calllog}"
      case "$*" in *" down -v"*) rm -f "${d}/lost" ;; esac
      if [ "${when}" != start ] && grep -qE -- "${when}" <<<"$*"; then
        touch "${d}/lost"
        case "$*" in *" down -v"*) ;; *) return 1 ;; esac
      fi
      if [ -e "${d}/lost" ] && grep -qE -- "${pattern}" <<<"$*"; then return 1; fi
      case "$*" in
        *" config") echo "name: compose" ;;
        *" down -v"*) [ "${want}" = compose_postgres_data ] || rm -f "${d}"/volume/* ;;
        "volume ls "*) ls "${d}/volume" ;;
        "ps -a "*"--filter "*) ls "${d}/box" ;;
        "ps -a "*)
          ls "${d}/box" | sed 's/$/,run/'
          if [ -e "${d}/pg-new" ]; then echo pg-new,wardyn-test-pg; elif [ -e "${d}/pg-old" ]; then echo pg-old,wardyn-test-pg; fi ;;
        "network ls "*"--filter "*) ls "${d}/net" | grep -v '^wardyn-internal$' || true ;;
        "network ls "*) ls "${d}/net" | sed 's/^n-own$/&,wardyn-int-run/; s/^wardyn-internal$/id,&/' ;;
        "network rm wardyn-internal") return 1 ;;
        "network inspect -f "*) case "${name}" in *-busy) echo 1 ;; *) echo 0 ;; esac ;;
        "rm -f -v pg-old") rm "${d}/pg-old" ;;
        "rm -f c-own") rm "${d}/box/c-own"; [ "${want}" != clean ] ;;
        "network rm n-own") rm "${d}/net/n-own"; [ "${want}" != clean ] ;;
        "volume inspect "*) [ -e "${d}/volume/$3" ] ;;
        "container inspect "*) [ -e "${d}/box/$3" ] ;;
        "network inspect "*) [ -e "${d}/net/$3" ] ;;
        "inspect "*|"image inspect "*) return 1 ;;
      esac
    }
    # shellcheck source=/dev/null
    . "${FUNCS}"
    unset WARDYN_NS
    _confirm() {
      rm -f "${d}/lost"
      if [ "${when}" = asked ]; then touch "${d}/lost"; fi
      if [ -n "${change}" ]; then touch "${d}/${change}"; fi
    }
    cmd_up() { echo cmd_up >> "${calllog}"; }
    "${cmd}" < /dev/null
  ) > "${out}" 2>&1 || rc=$?
  if [ "${want}" = clean ]; then
    [ "${rc}" = 0 ] || fail "${name}: exit ${rc}: $(cat "${out}")"
    [ -z "$(ls "${d}/volume")$(ls "${d}/box")$(ls "${d}/net")$(ls "${d}" | grep '^pg-')" ] || fail "${name}: something was left"
    echo "ok  ${name}"; return
  fi
  [ "${rc}" != 0 ] || fail "${name}: it exited 0: $(cat "${out}")"
  if grep -qE 'Clean\.|Volumes removed' "${out}" || grep -q cmd_up "${calllog}"; then fail "${name}: it says it is done: $(cat "${out}")"; fi
  if [ "${want}" = nothing ]; then
    if grep -qE ' down |^docker (rm|rmi|network rm) ' "${calllog}"; then fail "${name}: something was removed: $(cat "${calllog}")"; fi
    grep -q 'Nothing was removed' "${out}" || fail "${name}: it does not say that nothing was removed: $(cat "${out}")"
  else
    grep -q -- "${want}" <<<"$(sed -n '/INCOMPLETE/,$p' "${out}")" || fail "${name}: ${want} is not named at the end: $(cat "${out}")"
  fi
  echo "ok  ${name}"
}

none='no-such-call'
run_lost all-answered               cmd_reset_all start "${none}" clean
run_lost volumes-unanswered         cmd_reset_all start '^volume ' nothing
run_lost sandboxes-unanswered       cmd_reset_all start '^ps -a' nothing
run_lost networks-unanswered        cmd_reset_all start '^network ' nothing
run_lost control-net-stuck          cmd_reset_all start "${none}" "could not remove the network wardyn-internal"
run_lost images-unanswered          cmd_reset_all start '^image ' nothing
run_lost project-unanswered         cmd_reset_all start ' config$' nothing
run_lost containers-unanswered      cmd_reset_all start ' ps -aq' nothing
run_lost unanswered-after-the-answer cmd_reset_all asked '^volume ' nothing
run_lost a-volume-appears           cmd_reset_all start "${none}" nothing volume/compose_audit
run_lost a-sandbox-appears          cmd_reset_all start "${none}" nothing box/c-new
run_lost test-pg-removed            cmd_reset_all start "${none}" clean
run_lost test-pg-replaced           cmd_reset_all start "${none}" nothing pg-new
run_lost creds-appear               cmd_reset_all start "${none}" nothing .wardyn/claude-subscription.json
run_lost sandbox-removal-unproven   cmd_reset_all '^rm -f c-own' '^(ps|container) ' c-own
run_lost network-removal-unproven   cmd_reset_all '^network rm n-own' '^network ' n-own
run_lost volume-removal-unproven    cmd_reset_all ' down -v' '^volume ' "did not answer.*compose_postgres_data"
run_lost reset-project-unanswered   cmd_reset start ' config$' nothing
run_lost reset-wardynd-unanswered   cmd_reset start ' ps -q' nothing
run_lost reset-volumes-unproven     cmd_reset ' down -v' '^volume ' 'did not answer'
run_lost reset-volume-kept          cmd_reset start "${none}" compose_postgres_data

echo "test-reset-all-stack-scope: PASS"
