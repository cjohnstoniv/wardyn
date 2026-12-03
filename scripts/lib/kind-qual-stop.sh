#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# scripts/lib/kind-qual-stop.sh: how scripts/kind-agent-sandbox-qual.sh stops the container of a step, settles it before the
# next step, records a container it could not stop, and tears the cluster down. Sourced by that script, which supplies STATE,
# BUNDLE, ERRLOG, DOCKER_SOCK, NAME, ADMIN_KC, KIND_CMD, LEDGER_IDS, ledger_pending and the other globals read below. It runs
# nothing by itself.
#
# Budgets (every docker call here runs under `timeout --kill-after=2`, so a stalled daemon cannot hold the run):
# - kill_tracked's first docker kill (before any of this) has its own allowance, QUAL_KILL_DOCKER_WAIT (10 s).
# - runner_stop has one wall-clock retry budget, QUAL_STOP_WAIT (30 s), from its start. Each call gets the time left, at least
#   1 s, plus the 2 s kill-after. That floor is per call: once a kill has spent the budget, each call left in that pass (the
#   inspect and the version probe) can still run its own 1 + 2 s, so there is no single bound of QUAL_STOP_WAIT + 3 s.
# - teardown has one wall-clock budget for all of its daemon calls (docker ps, kind delete, the leftover check),
#   QUAL_TEARDOWN_WAIT (120 s), each call under the same `timeout --kill-after=2`. A call that times out, or a daemon already
#   known unresponsive (the stop just timed out or `docker version` failed), skips the rest of teardown: the state is kept
#   and its path and a pinned inspect hint are printed.

# runner_stop: the step's container is stopped on the daemon, whatever became of its docker client and process group (`tracked`
# forgets the group when the client exits). docker kill, repeated, until `docker inspect` gives evidence, and only then is the
# recorded id dropped:
#   stopped: inspect exits 0 and its stdout is exactly `false`;
#   absent:  `docker version` answered in the same pass, inspect exited non-zero, and its stderr is the daemon's own one-line
#            not-found message for THIS id (a socket or dial error is not one). Measured on docker client and server 29.6.1:
#            `error: no such object: <id>` (lowercase, rc 1, nothing on stdout); older forms are accepted too.
# Otherwise run.cid stays, the id is appended to unstopped.cids, and runner_stop returns 1. DAEMON_DOWN=1 when the last
# pass got no answer from the daemon (a timeout, or no `docker version`).
RUNNER_UNSTOPPED="" IN_EXIT=0 STOP_DEADLINE=0 DAEMON_DOWN=0 TD_DEADLINE=0 TD_STALLED=0 REPORTED=""
stop_call() { local rem=$((STOP_DEADLINE - SECONDS)); ((rem >= 1)) || rem=1; timeout --kill-after=2 "${rem}" "$@"; }
runner_stop() {
  local cid why="" out err ver rc m wait_s="${QUAL_STOP_WAIT:-30}"
  [[ -s "${STATE}/run.cid" ]] || return 0
  cid="$(cat "${STATE}/run.cid")"; STOP_DEADLINE=$((SECONDS + wait_s))
  while :; do
    DAEMON_DOWN=0
    stop_call docker kill "${cid}" >/dev/null 2>&1 || true
    stop_call docker inspect -f '{{.State.Running}}' "${cid}" >"${STATE}/stop.out" 2>"${STATE}/stop.err"; rc=$?
    out="$(cat "${STATE}/stop.out")"; err="$(cat "${STATE}/stop.err")" # $(...) drops one trailing newline
    if ((rc == 0)); then
      if [[ "${out}" == false ]]; then rm -f "${STATE}/run.cid"; return 0; fi
      why="inspect said '${out:0:80}' (rc 0)"
    else
      ver="$(stop_call docker version --format '{{.Server.Version}}' 2>/dev/null)"
      { [[ -n "${ver}" ]] && ((rc != 124 && rc != 137)); } || DAEMON_DOWN=1
      for m in object container; do # the not-found message of this id, exactly
        [[ -n "${ver}" && ( "${err}" == "error: no such object: ${cid}" || "${err}" == "Error: No such ${m}: ${cid}" || "${err}" == "Error response from daemon: No such ${m}: ${cid}" ) ]] \
          && { rm -f "${STATE}/run.cid"; return 0; }
      done
      why="inspect rc ${rc}: ${err:0:160}; daemon version '${ver}'"
    fi
    ((SECONDS < STOP_DEADLINE)) || break; sleep 1
  done
  RUNNER_UNSTOPPED="${cid}"; grep -qxF -- "${cid}" "${STATE}/unstopped.cids" 2>/dev/null || echo "${cid}" >>"${STATE}/unstopped.cids"
  echo "qual: the runner container ${cid} could not be shown stopped within ${wait_s} s (${why})" >&2
  return 1
}
# fresh_cid: before a step writes a new run.cid (docker run --cidfile refuses an existing file), the last container is settled. An
# id is never dropped unproven: a step refuses; on exit the id is already in unstopped.cids, so run.cid is released.
fresh_cid() {
  [[ -s "${STATE}/run.cid" ]] || { rm -f "${STATE}/run.cid"; return 0; }
  runner_stop && return 0
  [[ "${IN_EXIT}" != 1 ]] || { rm -f "${STATE}/run.cid"; return 0; }
  return 1
}
# report_unstopped: every id in unstopped.cids not yet reported is written to stderr with the pinned inspect hint, to the bundle's
# error log, to <bundle>/unstopped.cids, and to RESULT. The first report makes RESULT `FAIL the runner containers <ids> could not
# be shown stopped (RESULT was: <what it said>)`; a later one appends `; also not shown stopped: <ids>` and replaces nothing.
report_unstopped() {
  local id new="" all=""
  while read -r id; do
    [[ -n "${id}" ]] || continue
    all+="${id} "; [[ " ${REPORTED} " == *" ${id} "* ]] || new+="${id} "
  done < <(sort -u "${STATE}/unstopped.cids" 2>/dev/null)
  [[ -n "${new}" ]] || return 0
  printf 'qual: runner containers not shown stopped: %s\nqual: to inspect them: docker -H unix://%s inspect %s\nqual: the state is kept at %s\n' \
    "${new}" "${DOCKER_SOCK}" "${all}" "${STATE}" | tee -a "${ERRLOG:-/dev/null}" >&2
  if [[ -d "${BUNDLE:-}" ]]; then
    sort -u "${STATE}/unstopped.cids" >"${BUNDLE}/unstopped.cids"
    if [[ -z "${REPORTED}" ]]; then
      printf 'FAIL the runner containers %scould not be shown stopped (RESULT was: %s)\n' "${new}" "$(cat "${BUNDLE}/RESULT" 2>/dev/null)" >"${BUNDLE}/RESULT"
    else
      printf '%s; also not shown stopped: %s\n' "$(cat "${BUNDLE}/RESULT")" "${new% }" >"${BUNDLE}/RESULT"
    fi
  fi
  REPORTED+=" ${new}"
}
# mark_failed <why>: a run whose RESULT says PASS or KATA-UNAVAILABLE had a cleanup that did not finish, so RESULT becomes a FAIL
# (any other RESULT, a FAIL or ABORTED-MEMORY already, stays).
mark_failed() {
  local r
  [[ -d "${BUNDLE:-}" ]] || return 0
  r="$(cat "${BUNDLE}/RESULT" 2>/dev/null)"
  case "${r}" in PASS | KATA-UNAVAILABLE) printf 'FAIL %s (RESULT was: %s)\n' "$1" "${r}" >"${BUNDLE}/RESULT" ;; esac
}
# td_call: a daemon call of teardown, under the teardown budget; after the first timeout (or once the budget is spent) none runs.
td_call() {
  local rem=$((TD_DEADLINE - SECONDS)) rc
  ((TD_STALLED == 0)) || return 124
  ((rem >= 1)) || { TD_STALLED=1; return 124; }
  timeout --kill-after=2 "${rem}" "$@"; rc=$?
  ((rc != 124 && rc != 137)) || TD_STALLED=1
  return "${rc}"
}
td_skip() { # <why>: the rest of teardown does not run; the state is kept and a person can look
  printf 'qual: teardown stopped: %s; the rest of it is skipped and the state is kept at %s\nqual: to look: docker -H unix://%s ps -a --filter label=io.x-k8s.kind.cluster=%s\n' \
    "$1" "${STATE}" "${DOCKER_SOCK}" "${NAME}" >&2
}
# teardown, from the trap, only when this process made the cluster
teardown() {
  local now rc
  TD_DEADLINE=$((SECONDS + ${QUAL_TEARDOWN_WAIT:-120})); TD_STALLED=0
  [[ "${DAEMON_DOWN}" != 1 ]] || { td_skip "the docker daemon did not answer while the runner container was being stopped"; return 1; }
  # -a: a stopped or OOM-killed node still carries the label and is still removed.
  td_call docker ps -aq --no-trunc --filter "label=io.x-k8s.kind.cluster=${NAME}" >"${STATE}/td.ps" || { td_skip "docker ps failed or timed out; deleting nothing"; return 1; }
  now="$(sort "${STATE}/td.ps")"
  # A create that did not finish: step 4 saw no container with this label, so what carries it now is this run's.
  [[ "${ledger_pending}" != 1 ]] || LEDGER_IDS="${now}"
  if [[ "${now}" != "${LEDGER_IDS}" ]]; then
    printf 'qual: teardown REFUSED: the containers now labelled for %s are [%s], the ledger has [%s]; deleting nothing\n' \
      "${NAME}" "$(tr '\n' ' ' <<<"${now}")" "$(tr '\n' ' ' <<<"${LEDGER_IDS}")" >&2
    # Deleting is left to the operator once the two lists are reconciled: nothing here selects containers by label.
    printf 'qual: to inspect them: docker -H unix://%s inspect %s\n' "${DOCKER_SOCK}" "$(tr '\n' ' ' <<<"${now}"$'\n'"${LEDGER_IDS}" | tr -s ' ' '\n' | sort -u | tr '\n' ' ')" >&2
    printf 'qual: delete nothing until their identities match what this run made\n' >&2
    return 1
  fi
  fresh_cid || return 1
  td_call "${KIND_CMD[@]}" delete cluster --name "${NAME}" --kubeconfig "${ADMIN_KC}"; rc=$?
  ((rc != 0)) || rm -f "${STATE}/run.cid"
  ((rc == 0)) || { td_skip "kind delete exited ${rc}"; return 1; }
  td_call docker ps -aq --filter "label=io.x-k8s.kind.cluster=${NAME}" >"${STATE}/td.ps" || { td_skip "the leftover check failed or timed out"; return 1; }
  if [[ -n "$(cat "${STATE}/td.ps")" ]]; then
    echo "qual: teardown: a container labelled for ${NAME} remains after kind delete" >&2
    return 1
  fi
  return 0
}
