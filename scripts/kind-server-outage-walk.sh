#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# The server cluster's long control-plane outage (#4085), on the `make kind-quickstart` cluster, which this walk never
# creates or deletes. Postgres is frozen for KIND_DB_STOP_MIN minutes (default 70, past the proxy's renew window) with
# two interactive runs up, each with a file written before the freeze:
#
#   A. its proxy lives through: once Postgres is back, the proxy recovers its token (run.token.recover) within 120 s,
#      the agent pod keeps its UID, no run.lost row is written, and the file is unchanged.
#   B. at minute 40 its proxy pod is deleted without its agent (--cascade=orphan), as the server's own
#      ServiceAccount, which may not patch pods: the server Role's `delete` alone must do it. Nothing is left to
#      recover B, so after the outage hold it is marked lost and kept: run.lost with kept true, the agent pod with the
#      same UID, Running and with no owner, the file unchanged and no network. Its revive then brings the network
#      back, and the agent pod keeps its UID.
#
# "No network" is a conclusive refused or timed-out dial from B to a listener the walk keeps up for the whole hold, in
# a namespace of its own (PROBE_NS), checked in the same step from a peer pod there and with B's dial tool checked
# against a listener in B's own pod. Each dial prints probe=connected, probe=refused-or-timeout or probe=no-tool, then
# probe_ran=1; anything else is inconclusive and fails.
#
# Needs: the run namespace's NetworkPolicy verdict proven (Calico, deploy/kind/quickstart.sh); a leg B run.lost row
# with kept false fails fast as "namespace verdict not proven". Wall time about 110 minutes.
#
# GUARD: self-skips unless WARDYN_TEST_K8S=1, and a hand run must set WARDYN_ACK_SHARED_QUICKSTART=1: it freezes the
# cluster's Postgres and deletes a run's proxy pod.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"
# shellcheck source=scripts/lib/common.sh
source "${ROOT}/scripts/lib/common.sh"
# shellcheck source=scripts/lib/walk-api.sh
source "${ROOT}/scripts/lib/walk-api.sh"

if [[ "${WARDYN_TEST_K8S:-}" != "1" ]]; then
  skip_lane "kind-server-outage-walk: set WARDYN_TEST_K8S=1 to run the cluster-dependent walk (skipping)."
fi
if [[ "${WARDYN_ACK_SHARED_QUICKSTART:-}" != "1" ]]; then
  skip_lane "kind-server-outage-walk: set WARDYN_ACK_SHARED_QUICKSTART=1 to confirm the wardyn-quickstart cluster may have its Postgres frozen and a run's proxy pod deleted."
fi

wardyn_pick_docker_host

die() { echo "ERROR: $*" >&2; exit 1; }
step() { printf '\n\033[1;34m==>\033[0m %s\n' "$*"; }
pass() { printf '  \033[1;32m[pass]\033[0m %s\n' "$*"; }
fail() { printf '  \033[1;31m[FAIL]\033[0m %s\n' "$*"; FAILED=1; }
FAILED=0

for bin in kubectl curl jq docker; do
  command -v "${bin}" >/dev/null 2>&1 || die "${bin} not found on PATH"
done

STOP_MIN="${KIND_DB_STOP_MIN:-70}"
DELETE_AT_MIN="${KIND_PROXY_DELETE_AT_MIN:-40}"
[[ "${STOP_MIN}" =~ ^[0-9]+$ && "${DELETE_AT_MIN}" =~ ^[0-9]+$ && "${DELETE_AT_MIN}" -lt "${STOP_MIN}" ]] \
  || die "KIND_DB_STOP_MIN (${STOP_MIN}) and KIND_PROXY_DELETE_AT_MIN (${DELETE_AT_MIN}) must be whole minutes, the delete first"
CLUSTER="${WARDYN_QUICKSTART_CLUSTER:-wardyn-quickstart}"
CONTEXT="kind-${CLUSTER}"
KIND_NODE="${CLUSTER}-control-plane"
NAMESPACE="wardyn"
RUNS_NAMESPACE="wardyn-runs"
RELEASE="wardyn"
BASE="http://127.0.0.1:${WARDYN_QUICKSTART_HTTP_PORT:-8280}"
PROOF="/tmp/outage-walk-proof"
TMP="$(mktemp -d /tmp/wardyn-kind-server-outage.XXXXXX)"

k() { kubectl --context "${CONTEXT}" "$@"; }
psql1() { k -n "${NAMESPACE}" exec deployment/postgres -- psql -U wardyn -d wardyn -tAc "$1" 2>&1; }
pg_signal() { docker exec "${KIND_NODE}" pkill "-$1" -x postgres; }
agent_exec() { k -n "${RUNS_NAMESPACE}" exec "wardyn-agent-$1" -c agent -- sh -c "$2"; }
pod_field() { k -n "${RUNS_NAMESPACE}" get pod "$1" -o jsonpath="$2" 2>/dev/null; }
audit_n() { psql1 "SELECT count(*) FROM audit_events WHERE run_id = '$1' AND action = '$2' $3"; }
reaches_proxy() { agent_exec "$1" 'socat -u /dev/null TCP:wardyn-proxy:3128,connect-timeout=2' >/dev/null 2>&1; }

PROBE_NS="wardyn-outage-walk-probe"
PROBE_PORT=18080
# probe_result OUTPUT -> connected, refused-or-timeout or no-tool, from a dial's markers; inconclusive when the dial
# never printed probe_ran=1 (its exec failed) or printed no single result.
probe_result() {
  local r
  [[ "$1" == *"probe_ran=1"* ]] || { echo inconclusive; return; }
  r="$(grep -xE 'probe=(connected|refused-or-timeout|no-tool)' <<<"$1")"
  [[ -n "${r}" && "$(grep -c . <<<"${r}")" -eq 1 ]] || { echo inconclusive; return; }
  echo "${r#probe=}"
}
# The probes dial with socat, which the agent image installs (deploy/images/claude-code/Dockerfile); it has no nc.
# dial_script HOST PORT -> one socat dial of HOST:PORT that prints its markers.
dial_script() {
  printf 'if ! command -v socat >/dev/null 2>&1; then echo probe=no-tool; elif socat -u /dev/null TCP:%s:%s,connect-timeout=3 >/dev/null 2>&1; then echo probe=connected; else echo probe=refused-or-timeout; fi; echo probe_ran=1' "$1" "$2"
}
# own_listener_script -> a dial of a listener started in the same pod: whether its dial tool runs, network or none.
own_listener_script() {
  printf '%s' 'command -v socat >/dev/null 2>&1 || { echo probe=no-tool; echo probe_ran=1; exit 0; }
socat -u TCP-LISTEN:18081,bind=127.0.0.1,reuseaddr,fork /dev/null >/dev/null 2>&1 & l=$!
sleep 1
if socat -u /dev/null TCP:127.0.0.1:18081,connect-timeout=2 >/dev/null 2>&1; then echo probe=connected; else echo probe=refused-or-timeout; fi
kill "$l" 2>/dev/null; echo probe_ran=1'
}
peer_dial() { probe_result "$(k -n "${PROBE_NS}" exec peer -- sh -c "$(dial_script "$1" "$2")" 2>/dev/null)"; }
agent_dial() { probe_result "$(agent_exec "$1" "$(dial_script "$2" "$3")" 2>/dev/null)"; }
agent_tool() { probe_result "$(agent_exec "$1" "$(own_listener_script)" 2>/dev/null)"; }

FROZEN=""
RUN_A=""
RUN_B=""
PROBE_MADE=""
cleanup() {
  [[ -n "${FROZEN}" ]] && pg_signal CONT >/dev/null 2>&1
  [[ -n "${PROBE_MADE}" ]] && k delete namespace "${PROBE_NS}" --wait=false >/dev/null 2>&1
  for rid in "${RUN_A}" "${RUN_B}"; do
    [[ -n "${rid}" ]] && curl -sS --max-time 10 -X POST "${BASE}/api/v1/runs/${rid}/kill" -H "Authorization: Bearer ${ADMIN_TOKEN:-}" >/dev/null 2>&1
  done
  rm -rf "${TMP}"
}
trap cleanup EXIT

step "checking the cluster is up (never created or deleted here)"
k -n "${NAMESPACE}" get deployment "${RELEASE}" >/dev/null 2>&1 || die "no wardyn release on ${CONTEXT}: run make kind-quickstart"
ADMIN_TOKEN="$(k -n "${NAMESPACE}" get secret wardyn-auth -o jsonpath='{.data.admin-token}' 2>/dev/null | base64 -d 2>/dev/null)"
[[ -n "${ADMIN_TOKEN}" ]] || die "could not read the admin token from Secret wardyn-auth"
api() { walk_api "${BASE}" "${ADMIN_TOKEN}" "${TMP}/resp.json" 10 "$@"; }
wait_healthy "${BASE}" 30 2 || die "${BASE}/healthz did not answer"
pass "cluster reachable at ${BASE}"

step "the server's ServiceAccount may delete pods but not patch them"
SA="$(k -n "${NAMESPACE}" get deployment "${RELEASE}" -o jsonpath='{.spec.template.spec.serviceAccountName}')"
[[ -n "${SA}" ]] || die "could not read the server Deployment's ServiceAccount"
AS="--as=system:serviceaccount:${NAMESPACE}:${SA}"
if k "${AS}" -n "${RUNS_NAMESPACE}" auth can-i patch pods >/dev/null 2>&1; then
  die "${SA} may patch pods in ${RUNS_NAMESPACE}: the orphan delete would not show that delete alone suffices"
fi
k "${AS}" -n "${RUNS_NAMESPACE}" auth can-i delete pods >/dev/null 2>&1 || die "${SA} may not delete pods in ${RUNS_NAMESPACE}"
pass "${SA}: patch pods no, delete pods yes"

# start_run -> an interactive run with its agent and proxy Running and the proof file written; prints the run id.
start_run() {
  local code rid
  code=$(api POST /api/v1/runs '{"agent":"claude-code","repo":"local:kind-server-outage","interactive":true,
    "inline_policy":{"allowed_domains":[],"first_use_approval":"always_deny","min_confinement_class":"CC1","auto_stop_after_sec":-1,
    "resources":{"cpu_millis":250,"memory_mib":256}}}')
  [[ "${code}" == "200" || "${code}" == "201" ]] || { cat "${TMP}/resp.json" >&2; die "POST /runs answered ${code}"; }
  rid="$(jq -r '.id' "${TMP}/resp.json")"
  [[ -n "${rid}" && "${rid}" != "null" ]] || die "create-run response carried no id"
  for pod in "wardyn-agent-${rid}" "wardyn-proxy-${rid}"; do
    for _ in $(seq 1 90); do
      [[ "$(pod_field "${pod}" '{.status.phase}')" == "Running" ]] && break
      sleep 2
    done
    [[ "$(pod_field "${pod}" '{.status.phase}')" == "Running" ]] || die "pod ${pod} never reached Running"
  done
  agent_exec "${rid}" "echo ${rid} > ${PROOF}" || die "could not write the proof file in run ${rid}"
  echo "${rid}"
}

proof_unchanged() { [[ "$(agent_exec "$1" "cat ${PROOF}" 2>/dev/null)" == "$1" ]]; }

step "starting runs A and B"
# start_run dies in a subshell: the `|| die` is what stops the walk, before anything is frozen.
RUN_A="$(start_run)" || die "could not start run A"
RUN_B="$(start_run)" || die "could not start run B"
UID_A="$(pod_field "wardyn-agent-${RUN_A}" '{.metadata.uid}')"
UID_B="$(pod_field "wardyn-agent-${RUN_B}" '{.metadata.uid}')"
[[ -n "${RUN_A}" && -n "${RUN_B}" && -n "${UID_A}" && -n "${UID_B}" ]] \
  || die "runs A (${RUN_A:-none}, agent ${UID_A:-none}) and B (${RUN_B:-none}, agent ${UID_B:-none}) are not both up: nothing is frozen"
pass "run A ${RUN_A} (agent ${UID_A}), run B ${RUN_B} (agent ${UID_B})"

step "starting the probe listener and its peer in ${PROBE_NS}, up for the whole hold"
IMAGE="$(pod_field "wardyn-agent-${RUN_A}" '{.spec.containers[?(@.name=="agent")].image}')"
[[ -n "${IMAGE}" ]] || die "could not read run A's agent image for the probe pods"
k create namespace "${PROBE_NS}" >/dev/null || die "could not create namespace ${PROBE_NS}"
PROBE_MADE=1
k -n "${PROBE_NS}" run listener --image="${IMAGE}" --image-pull-policy=IfNotPresent --restart=Never --command -- \
  socat -u "TCP-LISTEN:${PROBE_PORT},reuseaddr,fork" /dev/null >/dev/null \
  || die "could not start the probe listener"
k -n "${PROBE_NS}" run peer --image="${IMAGE}" --image-pull-policy=IfNotPresent --restart=Never --command -- sleep 86400 >/dev/null \
  || die "could not start the probe peer"
k -n "${PROBE_NS}" wait --for=condition=Ready pod/listener pod/peer --timeout=180s >/dev/null || die "the probe pods never became Ready"
LISTENER_IP="$(k -n "${PROBE_NS}" get pod listener -o jsonpath='{.status.podIP}')"
[[ -n "${LISTENER_IP}" ]] || die "the probe listener has no pod IP"
# Ready means the container started, not that socat is listening yet: give the first dial a few tries.
reached=""
for _ in $(seq 1 10); do
  [[ "$(peer_dial "${LISTENER_IP}" "${PROBE_PORT}")" == "connected" ]] && { reached=1; break; }
  sleep 1
done
[[ -n "${reached}" ]] || die "the probe peer cannot reach the listener at ${LISTENER_IP}:${PROBE_PORT}"
pass "listener ${LISTENER_IP}:${PROBE_PORT} answers its peer"

step "freezing Postgres for ${STOP_MIN} minutes"
pg_signal STOP || die "could not freeze Postgres on ${KIND_NODE}"
FROZEN=1
T0="$(date +%s)"
until (( $(date +%s) - T0 >= DELETE_AT_MIN * 60 )); do sleep 30; done

step "minute ${DELETE_AT_MIN}: deleting B's proxy pod without its agent, as ${SA}"
k "${AS}" -n "${RUNS_NAMESPACE}" delete pod "wardyn-proxy-${RUN_B}" --cascade=orphan --wait \
  || die "the orphan delete of B's proxy pod as ${SA} was refused"
[[ "$(pod_field "wardyn-agent-${RUN_B}" '{.metadata.uid}')" == "${UID_B}" ]] || die "B's agent pod went with its proxy pod"
[[ -z "$(pod_field "wardyn-agent-${RUN_B}" '{.metadata.ownerReferences}')" ]] || fail "B's agent pod still has an owner after the orphan delete"
pass "B's proxy pod gone; its agent pod ${UID_B} is left with no owner"

until (( $(date +%s) - T0 >= STOP_MIN * 60 )); do sleep 30; done
step "thawing Postgres after ${STOP_MIN} minutes"
pg_signal CONT || die "could not thaw Postgres on ${KIND_NODE}"
FROZEN=""
BACK="$(date +%s)"
wait_healthy "${BASE}" 60 2 || die "${BASE}/healthz did not answer after the thaw"

step "A: its proxy recovers its token within 120 s"
recovered=""
for _ in $(seq 1 60); do
  [[ "$(audit_n "${RUN_A}" run.token.recover "AND time >= to_timestamp(${BACK})")" -ge 1 ]] 2>/dev/null && { recovered=1; break; }
  sleep 2
done
[[ -n "${recovered}" ]] && pass "run A recovered its token" || fail "run A wrote no run.token.recover row within 120 s of the thaw"
[[ "$(pod_field "wardyn-agent-${RUN_A}" '{.metadata.uid}')" == "${UID_A}" ]] && pass "A's agent pod kept its UID" || fail "A's agent pod changed"
[[ "$(audit_n "${RUN_A}" run.lost "")" == "0" ]] && pass "no run.lost row for A" || fail "run A was marked lost"
proof_unchanged "${RUN_A}" && pass "A's file is unchanged" || fail "A's file changed or is gone"

step "B: marked lost and kept once the outage hold ends"
kept=""
for _ in $(seq 1 120); do
  if [[ "$(audit_n "${RUN_B}" run.lost "AND data->>'kept' = 'false'")" -ge 1 ]] 2>/dev/null; then
    die "namespace verdict not proven: run B's run.lost row says kept false"
  fi
  [[ "$(audit_n "${RUN_B}" run.lost "AND data->>'kept' = 'true'")" -ge 1 ]] 2>/dev/null && { kept=1; break; }
  sleep 30
done
[[ -n "${kept}" ]] || die "run B was not marked lost and kept within an hour of the thaw"
pass "run.lost kept:true for B"
[[ "$(pod_field "wardyn-agent-${RUN_B}" '{.metadata.uid}')" == "${UID_B}" ]] || fail "B's agent pod changed"
[[ "$(pod_field "wardyn-agent-${RUN_B}" '{.status.phase}')" == "Running" ]] || fail "B's agent pod is not Running"
[[ -z "$(pod_field "wardyn-agent-${RUN_B}" '{.metadata.ownerReferences}')" ]] || fail "B's agent pod has an owner"
proof_unchanged "${RUN_B}" && pass "B's file is unchanged" || fail "B's file changed or is gone"
probe_ok=1
r="$(peer_dial "${LISTENER_IP}" "${PROBE_PORT}")"
[[ "${r}" == "connected" ]] || { probe_ok=""; fail "the listener did not answer its peer now (${r}): B's dial proves nothing"; }
r="$(agent_tool "${RUN_B}")"
[[ "${r}" == "connected" ]] || { probe_ok=""; fail "B's dial tool did not reach a listener in its own pod (${r}): B's dial proves nothing"; }
if [[ -n "${probe_ok}" ]]; then
  r="$(agent_dial "${RUN_B}" "${LISTENER_IP}" "${PROBE_PORT}")"
  case "${r}" in
    refused-or-timeout) pass "B's agent cannot reach the live listener" ;;
    connected) fail "B's agent reaches the live listener while kept" ;;
    *) fail "B's dial of the listener was inconclusive (${r})" ;;
  esac
  r="$(agent_dial "${RUN_B}" wardyn-proxy 3128)"
  case "${r}" in
    refused-or-timeout) pass "B's agent reaches no proxy" ;;
    connected) fail "B's agent reaches a proxy while kept" ;;
    *) fail "B's dial of its proxy was inconclusive (${r})" ;;
  esac
fi

step "B: its revive brings the network back"
code=$(api POST "/api/v1/runs/${RUN_B}/revive" '')
[[ "${code}" == "200" ]] || { cat "${TMP}/resp.json" >&2; fail "revive of B answered ${code}"; }
back=""
for _ in $(seq 1 60); do
  reaches_proxy "${RUN_B}" && { back=1; break; }
  sleep 2
done
[[ -n "${back}" ]] && pass "B's agent reaches its new proxy" || fail "B's agent did not reach a proxy within 120 s of the revive"
[[ "$(pod_field "wardyn-agent-${RUN_B}" '{.metadata.uid}')" == "${UID_B}" ]] && pass "B's agent pod kept its UID" || fail "B's agent pod changed"

if [[ "${FAILED}" -ne 0 ]]; then
  echo "kind-server-outage-walk: FAILED" >&2
  exit 1
fi
echo "kind-server-outage-walk: PASS"
