#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# The cases of test-kind-agent-sandbox-qual.sh about stopping a runner container on the daemon (o, o2, o3, oa-oe, oh, oi, ol). It is sourced by that test, which supplies the fakes (a "daemon" job per container that outlives its killed client,
# docker kill and docker inspect), run_case, want_rc, want_result, passed and fail. It does nothing by itself.
[[ "${BASH_SOURCE[0]}" != "$0" ]] || { echo "test-kind-agent-sandbox-qual-stop.sh is sourced by test-kind-agent-sandbox-qual.sh" >&2; exit 2; }

# job_stopped <label>: the fake daemon's job of this case (one container, made by the client that was killed) was docker-killed
# by its own id, was read as stopped by docker inspect, and is not alive; no other id was killed. Leaves the job's id in JOBCID.
JOBCID=""
job_stopped() {
  local jf pid
  jf=("${c}"/job.*); [[ ${#jf[@]} == 1 && -s "${jf[0]}" ]] || fail "$1: the fake daemon did not hold exactly one job"
  JOBCID="${jf[0]##*/job.}"; pid="$(cat "${jf[0]}")"
  [[ -s "${c}/killed" && -z "$(grep -vxF "${JOBCID}" "${c}/killed")" ]] || fail "$1: the ids docker-killed are not only the job's ${JOBCID}: $(cat "${c}/killed" 2>/dev/null)"
  [[ -n "$(awk -F'\t' -v id="${JOBCID}" '$1 == "STOPPED" && $2 == id' "${c}/log")" ]] || fail "$1: docker inspect never read the job ${JOBCID} as stopped"
  [[ ! -d "/proc/${pid}" || "$(awk '{print $3}' "/proc/${pid}/stat" 2>/dev/null)" == Z ]] || fail "$1: the job ${JOBCID} (pid ${pid}) is still alive after the run"
}
# stopped_before_delete <label>: the stop was seen before the cluster was torn down
stopped_before_delete() {
  local at del
  at="$(awk -F'\t' -v id="${JOBCID}" '$1 == "STOPPED" && $2 == id {print NR; exit}' "${c}/log")"
  del="$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/ {print NR; exit}' "${c}/log")"
  [[ -n "${at}" && -n "${del}" ]] && ((at < del)) || fail "$1: the job was not seen stopped (log line '${at}') before kind delete (line '${del}')"
}
# unconfirmed <label> [rc]: the job's container could not be shown stopped. The run exits <rc> (1), RESULT is a FAIL naming it
# (never a clean ABORTED-MEMORY), stderr and the bundle's error log name it with the pinned inspect hint, the state is kept
# and unstopped.cids holds it. The fake's job is ended here, since the case may have refused its kill.
unconfirmed() {
  local jf pid
  want_rc "${2:-1}" "$1"
  jf=("${c}"/job.*); [[ ${#jf[@]} == 1 && -s "${jf[0]}" ]] || fail "$1: the fake daemon did not hold exactly one job"
  JOBCID="${jf[0]##*/job.}"; pid="$(cat "${jf[0]}")"
  [[ ! -d "/proc/${pid}" ]] || kill "${pid}" 2>/dev/null
  [[ "$(head -c4 "${c}/evidence/RESULT")" == FAIL ]] || fail "$1: RESULT is '$(cat "${c}/evidence/RESULT")', not a FAIL"
  grep -qF "${JOBCID}" "${c}/evidence/RESULT" && grep -q 'could not be shown stopped' "${c}/evidence/RESULT" || fail "$1: RESULT does not name the container: $(cat "${c}/evidence/RESULT")"
  grep -qF "${JOBCID}" "${c}/err" || fail "$1: stderr does not name the container"
  grep -qF "docker -H unix:///run/wardyn-docker.sock inspect ${JOBCID}" "${c}/err" || fail "$1: no pinned inspect hint for the id: $(tail -n3 "${c}/err")"
  grep -qF "${JOBCID}" "${c}/evidence/stderr.txt" || fail "$1: the bundle's error log does not name the container"
  SD=("${c}"/tmp/wardyn-sandbox-qual.*); [[ ${#SD[@]} == 1 && -d "${SD[0]}" ]] || fail "$1: the state directory was not kept"
  grep -qxF "${JOBCID}" "${SD[0]}/unstopped.cids" || fail "$1: unstopped.cids does not hold ${JOBCID}: $(cat "${SD[0]}/unstopped.cids" 2>/dev/null)"
}

# (o) the memory watchdog stops the running pass; the pass's container lives on the daemon after its client is killed, and is
# stopped there (killed by id, read as stopped) before the cluster is torn down
started=${SECONDS}
run_case o "mem-drop daemon-job"
((SECONDS - started < 25)) || fail "(o): the run took $((SECONDS - started)) s: the watchdog did not kill the pass (the fake pass sleeps 30 s)"
want_rc 1 "(o)"; want_result ABORTED-MEMORY "(o)"
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(o): the cluster was not torn down after the abort"
job_stopped "(o)"; stopped_before_delete "(o)"
passed o "available memory below the abort floor: the pass is killed, its daemon-side container is stopped by id and seen stopped before teardown, ABORTED-MEMORY, rc 1"

# (o2) the watchdog covers the compile too: no later step starts
started=${SECONDS}
run_case o2 "mem-drop-compile daemon-job"
((SECONDS - started < 25)) || fail "(o2): the run took $((SECONDS - started)) s: the watchdog did not kill the compile"
want_rc 1 "(o2)"; want_result ABORTED-MEMORY "(o2)"
job_stopped "(o2)"
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^(create|delete)/) || ($1 == "go" && $2 ~ /^(bash|go build)/) || ($1 == "docker" && $2 ~ /^build/)' "${c}/log")" ]] || fail "(o2): a step after the abort started"
passed o2 "memory below the floor during the compile: the compile is killed, its container stopped by id and seen stopped, ABORTED-MEMORY, and no cluster is made"

# (o3) a container that cannot be shown stopped is never a clean abort; teardown still runs, and its kind calls leave the old id
# in unstopped.cids (the id is moved there before any new cid is written)
EXTRA=(QUAL_STOP_WAIT=2)
run_case o3 "mem-drop daemon-job kill-fails"
unconfirmed "(o3)"
[[ "$(grep -cxF "${JOBCID}" "${c}/killed")" -ge 2 ]] || fail "(o3): the stop was not retried within its wait"
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(o3): teardown did not run"
[[ "$(sort -u "${SD[0]}/unstopped.cids")" == "${JOBCID}" ]] || fail "(o3): unstopped.cids was overwritten: $(cat "${SD[0]}/unstopped.cids")"
passed o3 "a container that survives docker kill: RESULT is FAIL naming its id (not ABORTED-MEMORY), rc 1, hint and bundle name it, the id kept in unstopped.cids through teardown"

# (oa) evidence that is not evidence: a missing socket, an id the daemon never named, a "true" with a diagnostic, "true" and a
# warning. Each leaves the container unconfirmed although the fake daemon did kill it.
for sc in sock-gone insp-other-id insp-true-diag insp-true-warn; do
  EXTRA=(QUAL_STOP_WAIT=2)
  run_case "oa-${sc}" "mem-drop daemon-job ${sc}"
  unconfirmed "(oa ${sc})"
done
passed oa "no 'no such' from a socket error or another id, and no 'true' with a diagnostic or a second line, is taken as the container stopped or gone"

# (ob) a stalled docker call cannot outlast the deadline (QUAL_STOP_WAIT 3; the fake's inspect sleeps 30 s)
started=${SECONDS}
EXTRA=(QUAL_STOP_WAIT=3)
run_case ob "mem-drop daemon-job insp-hang"
((SECONDS - started < 25)) || fail "(ob): the run took $((SECONDS - started)) s: a hung docker inspect outlasted the stop deadline"
unconfirmed "(ob)"
passed ob "a docker inspect that hangs ends at the deadline (+ kill-after), RESULT is FAIL naming the container, its id kept"

# (oc) a detached client: the suite's client exits 1 with its container alive, then the move step starts. The old container is
# stopped and read as stopped before the move step writes its cid.
run_case oc "suite-detached daemon-job"
job_stopped "(oc)"
at="$(awk -F'\t' -v id="${JOBCID}" '$1 == "STOPPED" && $2 == id {print NR; exit}' "${c}/log")"
mv="$(awk -F'\t' '$1 == "go" && $2 ~ /TestMoveState_K8sExportImport/ {print NR; exit}' "${c}/log")"
[[ -n "${at}" && -n "${mv}" ]] && ((at < mv)) || fail "(oc): the old container was not seen stopped (line '${at}') before the move step (line '${mv}')"
passed oc "a suite client that exits non-zero with its container alive: the container is stopped and confirmed before the move step starts"

# (od) the same, and the old container cannot be shown stopped: the move step refuses (rc 2), FAIL naming it, teardown keeps the id
EXTRA=(QUAL_STOP_WAIT=2)
run_case od "suite-detached daemon-job kill-fails"
unconfirmed "(od)" 2
[[ -z "$(awk -F'\t' '$1 == "go" && $2 ~ /TestMoveState_K8sExportImport/' "${c}/log")" ]] || fail "(od): the move step started over an unconfirmed container"
grep -q 'REFUSED' "${c}/err" || fail "(od): the move step did not refuse"
[[ "$(sort -u "${SD[0]}/unstopped.cids")" == "${JOBCID}" ]] || fail "(od): unstopped.cids was overwritten: $(cat "${SD[0]}/unstopped.cids")"
passed od "an unconfirmed old container: the next step refuses, rc 2, RESULT FAIL names it, unstopped.cids keeps it through teardown"

# (oe) a container that is really gone is confirmed absent: a failed step leaves its cid and no job, and the daemon's not-found
# line is the one docker 29.6.1 prints (default) or an older one (old-notfound); neither makes the run a stop failure
for sc in "" old-notfound; do
  run_case "oe${sc}" "kind-create-fails ${sc}"
  ! grep -q 'could not be shown stopped' "${c}/err" || fail "(oe ${sc:-measured}): a gone container was read as unconfirmed: $(grep 'could not be shown stopped' "${c}/err")"
  [[ ! -s "${c}/evidence/RESULT" ]] || ! grep -q 'could not be shown stopped' "${c}/evidence/RESULT" || fail "(oe ${sc:-measured}): RESULT names a stop failure"
  [[ -s "${c}/killed" ]] || fail "(oe ${sc:-measured}): the leftover container was never docker-killed (no stop ran)"
done
passed oe "a gone container's not-found line, as docker 29.6.1 prints it and in the older form, is confirmed absent"

# (oh) the failure is recorded before teardown's daemon calls: the container cannot be shown stopped, then teardown's first docker
# ps stalls. The fake saves RESULT and unstopped.cids as the ps starts; the run ends within both budgets, the state path printed.
started=${SECONDS}
EXTRA=(QUAL_STOP_WAIT=2 QUAL_TEARDOWN_WAIT=4)
run_case oh "mem-drop daemon-job kill-fails ps-stall"
((SECONDS - started < 25)) || fail "(oh): the run took $((SECONDS - started)) s: a stalled docker ps outlasted the teardown budget"
unconfirmed "(oh)"
grep -qF "FAIL the runner containers ${JOBCID} could not be shown stopped" "${c}/result.at-ps" 2>/dev/null || fail "(oh): RESULT did not hold the FAIL line when the ps stalled: $(cat "${c}/result.at-ps" 2>/dev/null)"
grep -qxF "${JOBCID}" "${c}/unstopped.at-ps" || fail "(oh): unstopped.cids did not hold the id when the ps stalled"
grep -q "teardown stopped: .*state is kept at ${c}/tmp/wardyn-sandbox-qual\." "${c}/err" || fail "(oh): no teardown-stopped line with the state path: $(tail -n4 "${c}/err")"
[[ -z "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete/' "${c}/log")" ]] || fail "(oh): kind delete ran after the ps stalled"
passed oh "a stalled teardown docker ps: the FAIL, the id and the bundle were written first; the run ends inside the budgets, state path printed"

# (oi) the daemon known unresponsive (inspect hung): teardown does not call it at all
started=${SECONDS}
EXTRA=(QUAL_STOP_WAIT=3 QUAL_TEARDOWN_WAIT=4)
run_case oi "mem-drop daemon-job insp-hang ps-stall"
((SECONDS - started < 25)) || fail "(oi): the run took $((SECONDS - started)) s"
unconfirmed "(oi)"
[[ ! -e "${c}/result.at-ps" ]] || fail "(oi): teardown called docker ps although the daemon had just timed out"
grep -q "teardown stopped: .*state is kept at ${c}/tmp/wardyn-sandbox-qual\." "${c}/err" || fail "(oi): no teardown-stopped line with the state path"
passed oi "an unresponsive daemon: teardown is skipped, the failure and the state path are reported"

# (ol) teardown makes a second unconfirmed container (kind delete's client is lost, its container lives): its id is appended to
# unstopped.cids and RESULT; the first failure text and the first id stay
EXTRA=(QUAL_STOP_WAIT=2 QUAL_TEARDOWN_WAIT=20)
run_case ol "mem-drop daemon-job kill-fails delete-detached"
want_rc 1 "(ol)"
jf=("${c}"/job.*); [[ ${#jf[@]} == 2 ]] || fail "(ol): the fake daemon holds ${#jf[@]} jobs, not 2"
for f in "${jf[@]}"; do kill "$(cat "${f}")" 2>/dev/null; done
res="$(cat "${c}/evidence/RESULT")"
re='^FAIL the runner containers ([^ ]+) could not be shown stopped \(RESULT was: ABORTED-MEMORY\); also not shown stopped: ([^ ]+)$'
[[ "${res}" =~ ${re} ]] || fail "(ol): RESULT is not the first failure with the second appended: ${res}"
id1="${BASH_REMATCH[1]}" id2="${BASH_REMATCH[2]}"
[[ "${id1}" != "${id2}" && -s "${c}/job.${id1}" && -s "${c}/job.${id2}" ]] || fail "(ol): RESULT's ids are not the two jobs': ${res}"
SD=("${c}"/tmp/wardyn-sandbox-qual.*)
[[ "$(sort "${SD[0]}/unstopped.cids")" == "$(printf '%s\n' "${id1}" "${id2}" | sort)" ]] || fail "(ol): unstopped.cids does not hold both: $(cat "${SD[0]}/unstopped.cids")"
grep -qF "${id1}" "${c}/evidence/stderr.txt" && grep -qF "${id2}" "${c}/evidence/stderr.txt" || fail "(ol): the bundle's error log does not name both"
passed ol "a second unconfirmed container made by teardown is appended to unstopped.cids and RESULT; the first failure text stays"
