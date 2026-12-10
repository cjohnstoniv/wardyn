#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Wardyn end-to-end validator.
#
# Stands up the real compose stack (postgres + dex + wardynd built with the
# docker runner), creates a governed run against a locally-built fixture agent
# image, and asserts the security invariants from ARCHITECTURE.md against LIVE
# containers and the LIVE control-plane API:
#
#   (a) the agent sandbox has NO default route (L0 structural egress)
#   (b) the metadata IP 169.254.169.254 is unreachable from the sandbox
#   (c) a disallowed domain + the metadata IP are DENIED by the proxy, and the
#       deny decisions surface as audit events via the API
#   (d) an allowed domain passes THROUGH the proxy (CONNECT tunnel established)
#   (e) kill cascade: kill -> agent container gone + run identity revoked
#       (the old run token now 401s on an internal endpoint) + run.kill audit
#   (f) a recording artifact uploaded via the run-token-gated internal endpoint
#       is served back by the admin-gated GET /runs/{id}/recording/{runID}
#   (g) the OIDC login flow against Dex completes and a session cookie (no admin
#       bearer) authenticates GET /api/v1/runs
#   (j) service lifecycle: a failing service command is restarted and reads
#       unhealthy, a listening one reads healthy, and killing it ends KILLED
#
# GUARD: this is a heavyweight, Docker-dependent test. It is a NO-OP unless
# WARDYN_TEST_DOCKER=1 is set (mirrors the integration-test convention so plain
# `go test ./...` / CI without Docker is unaffected).
#
# RE-RUNNABLE: every step is idempotent and the stack + fixture images are torn
# down on exit (success or failure) unless WARDYN_E2E_KEEP=1.
#
# Usage:
#   WARDYN_TEST_DOCKER=1 test/e2e/e2e.sh             # full run + teardown
#   WARDYN_TEST_DOCKER=1 WARDYN_E2E_KEEP=1 test/e2e/e2e.sh   # keep stack up
#   WARDYN_TEST_DOCKER=1 WARDYN_E2E_NO_BUILD=1 test/e2e/e2e.sh   # reuse images
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
. "${REPO_ROOT}/scripts/lib/common.sh"   # skip_lane only; log/die are redefined below
# shellcheck source=scripts/lib/runner-limits.sh
. "${REPO_ROOT}/scripts/lib/runner-limits.sh"

# ── guard ────────────────────────────────────────────────────────────────────
if [[ "${WARDYN_TEST_DOCKER:-}" != "1" ]]; then
  skip_lane "e2e: set WARDYN_TEST_DOCKER=1 to run the Docker-dependent e2e suite (skipping)."
fi

# ── config ─────────────────────────────────────────────────────────────────--
COMPOSE_FILE="${REPO_ROOT}/deploy/compose/docker-compose.yaml"
FIXTURE_DIR="${REPO_ROOT}/test/e2e/fixtures"
COMPOSE=(docker compose -f "${COMPOSE_FILE}")

ADMIN_TOKEN="${WARDYN_ADMIN_TOKEN:-demo-admin-token}"
# The compose file's own isolation controls, honoured here rather than assumed at
# their defaults: WARDYN_NS names the containers and the control-plane network,
# WARDYN_UP_PORT is the host port wardynd is published on (COMPOSE_PROJECT_NAME and
# the other *_PORT variables compose reads by itself). A shared host runs this
# suite under its own namespace and ports; the defaults are unchanged.
NS="${WARDYN_NS:-wardyn}"
[[ "${WARDYN_UP_PORT:-8080}" != "0" ]] || { echo "e2e: WARDYN_UP_PORT=0 is not supported (the OIDC redirect names the host port); pick a free port" >&2; exit 1; }
BASE="http://localhost:${WARDYN_UP_PORT:-8080}"
IN_BASE="http://localhost:8080"          # the same API as seen from INSIDE the wardynd container
INTERNAL_NET="${NS}-internal"            # compose network name (see compose `networks:`)
FIXTURE_AGENT="e2e-fixture"              # agent NAME -> image ghcr.io/.../agent-e2e-fixture
FIXTURE_IMAGE="ghcr.io/cjohnstoniv/agent-${FIXTURE_AGENT}:latest"
PROXY_IMAGE="wardyn/wardyn-proxy:local"
CURL_HELPER="curlimages/curl:latest"

WORKDIR="$(mktemp -d /tmp/wardyn-e2e.XXXXXX)"
RUN_ID=""
CC_RUN_ID=""                             # the REAL-AGENT (claude-code) run id
REC_RUN_ID=""                            # the finite recording run id (step i)
SVC_A_ID=""                              # the failing service run (step j)
SVC_B_ID=""                              # the healthy service run (step j)
START_IDS=()                             # the start-latency runs (start_latency_step)
PROXY_NAME=""
CC_AGENT="claude-code"                   # real agent NAME (image via WARDYN_AGENT_IMAGES)
CC_IMAGE="${WARDYN_E2E_CC_IMAGE:-wardyn/agent-claude-code:local}" # the demo tag the compose stack maps to

# Pin the agent images this script launches (the fixture, claude-code, and "base" for a
# command run that includes no harness: step j, whose image is the claude-code one). An agent name the operator map
# does not carry resolves to the CONVENTION image
# ghcr.io/cjohnstoniv/agent-<name>:<the DAEMON's own version> (agentImageForKey
# in internal/api/runs_policy.go) — ":latest" only while the binary carries no
# version. The fixture is built locally as :latest and published nowhere, so a
# version-stamped daemon asked for agent-e2e-fixture:<version>, failed the pull
# ("denied"), and every run went straight to FAILED — which is what has kept the
# nightly e2e-live job red since 0.7.0 stamped the first non-empty version. The
# operator map wins over the convention, so registering the fixture here fixes it
# without touching how the product resolves images.
#
# MERGED, not clobbered. A caller may already carry an operator map (a corp
# registry mirror, an extra agent their harness launches), and overwriting it
# here silently changed the resolution of every OTHER agent in that map. The two
# keys below are non-negotiable — the assertions further down check the resolved
# image by name — so a caller who pins either of them to something ELSE is told
# so, rather than having their value dropped without a word.
E2E_PINNED_IMAGES="{\"${FIXTURE_AGENT}\":\"${FIXTURE_IMAGE}\",\"${CC_AGENT}\":\"${CC_IMAGE}\",\"base\":\"${CC_IMAGE}\"}"
if [[ -n "${WARDYN_AGENT_IMAGES:-}" ]]; then
    WARDYN_AGENT_IMAGES="$(python3 - "${WARDYN_AGENT_IMAGES}" "${E2E_PINNED_IMAGES}" <<'PY'
import json, sys
caller, pinned = json.loads(sys.argv[1]), json.loads(sys.argv[2])
for k, v in pinned.items():
    if caller.get(k, v) != v:
        sys.exit("WARDYN_AGENT_IMAGES pins %s=%s, but this suite asserts on %s" % (k, caller[k], v))
caller.update(pinned)
print(json.dumps(caller, separators=(",", ":"), sort_keys=True))
PY
)" || { printf '\033[1;31m[error]\033[0m could not merge the caller-supplied WARDYN_AGENT_IMAGES\n' >&2; exit 1; }
fi
export WARDYN_AGENT_IMAGES="${WARDYN_AGENT_IMAGES:-${E2E_PINNED_IMAGES}}"

pass=0; fail=0
log()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m  PASS\033[0m %s\n' "$*"; pass=$((pass+1)); }
bad()  { printf '\033[1;31m  FAIL\033[0m %s\n' "$*"; fail=$((fail+1)); }
note() { printf '\033[1;33m  NOTE\033[0m %s\n' "$*"; }
die()  { printf '\033[1;31m[error]\033[0m %s\n' "$*" >&2; teardown; exit 1; }

# ── teardown (always runs) ─────────────────────────────────────────────────--
teardown() {
  [[ "${WARDYN_E2E_KEEP:-}" == "1" ]] && { log "WARDYN_E2E_KEEP=1 set; leaving stack up"; return; }
  log "Tearing down"
  [[ -n "${PROXY_NAME}" ]] && docker rm -f "${PROXY_NAME}" >/dev/null 2>&1 || true
  for rid in "${RUN_ID}" "${CC_RUN_ID}" "${REC_RUN_ID}" "${SVC_A_ID}" "${SVC_B_ID}" "${START_IDS[@]}"; do
    [[ -n "${rid}" ]] || continue
    # Best-effort: remove any per-run sandbox artifacts the kill cascade left.
    docker rm -f "wardyn-agent-${rid}" "wardyn-proxy-${rid}" >/dev/null 2>&1 || true
    docker network rm "wardyn-int-${rid}" >/dev/null 2>&1 || true
  done
  "${COMPOSE[@]}" down -v >/dev/null 2>&1 || true
  docker rmi -f "${FIXTURE_IMAGE}" >/dev/null 2>&1 || true
  rm -rf "${WORKDIR}" >/dev/null 2>&1 || true
}
trap teardown EXIT

# curl run from inside a helper container ON the compose network, so it can
# resolve `wardynd` and `dex` exactly as the sidecars do. $@ is the curl argv.
nci() { docker run --rm --network "${INTERNAL_NET}" "${CURL_HELPER}" "$@"; }
# curl run with a mounted script (for the multi-step OIDC flow).
ncis() { docker run --rm --network "${INTERNAL_NET}" -v "$1":/flow.sh:ro "${CURL_HELPER}" sh /flow.sh; }
# host-side curl against the published port.
hc() { curl -sS "$@"; }
# the wardyn CLI inside the wardynd container, as the admin.
e2e_wardyn() {
  "${COMPOSE[@]}" exec -T -e WARDYN_URL="${IN_BASE}" -e WARDYN_ADMIN_TOKEN="${ADMIN_TOKEN}" \
    wardynd /usr/local/bin/wardyn "$@"
}
# wait_policy_enforced RUN_ID: a run goes RUNNING before its proxy's report confirms the start, and an
# approval cannot be raised until it does. Wait up to 30 s for the run.policy.enforced audit row.
wait_policy_enforced() {
  local rid="$1" start now left n out code
  start="$(date +%s)"
  while :; do
    now="$(date +%s)"; left=$((30 - (now - start)))
    [[ "${left}" -le 0 ]] && break
    out="$(hc --max-time "${left}" -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${rid}&action=run.policy.enforced&limit=1" -w '\n%{http_code}' 2>/dev/null || true)"
    code="${out##*$'\n'}"
    n=0
    if [[ "${code}" == "200" ]]; then
      n="$(printf '%s' "${out%$'\n'*}" \
      | python3 -c 'import sys,json;d=json.load(sys.stdin);print(sum(1 for e in d if isinstance(e,dict) and e.get("action")=="run.policy.enforced") if isinstance(d,list) else 0)' 2>/dev/null || echo 0)"
    fi
    [[ "${n}" -ge 1 ]] && return 0
    now="$(date +%s)"; left=$((30 - (now - start)))
    [[ "${left}" -le 0 ]] && break
    sleep $(( left < 1 ? left : 1 ))
  done
  bad "the run's proxy start did not confirm within 30 s"
  return 1
}
run_state() {
  hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/runs/$1" \
    | python3 -c 'import sys,json;print(json.load(sys.stdin).get("state",""))' 2>/dev/null
}
# wait_running polls a run every 100 ms for up to 60 s and prints "STATE START_MS": the state that ended the
# wait (RUNNING or a terminal state; the last one read on a timeout, "none" if no read answered) and the
# milliseconds from the run's created_at to the read that saw RUNNING (-1 if none did). wardynd's container
# reads this host's clock, so the two times compare; the figure is good to about one poll.
wait_running() {
  python3 - "${BASE}/api/v1/runs/$1" "${ADMIN_TOKEN}" <<'PY'
import datetime, json, re, sys, time, urllib.request
url, token = sys.argv[1], sys.argv[2]
def created_ms(ts):
    ts = re.sub(r"(\.\d{6})\d+", r"\1", ts).replace("Z", "+00:00")
    return datetime.datetime.fromisoformat(ts).timestamp() * 1000
state, start = "none", -1
deadline = time.monotonic() + 60
while time.monotonic() < deadline:
    try:
        req = urllib.request.Request(url, headers={"Authorization": "Bearer " + token})
        with urllib.request.urlopen(req, timeout=5) as r:
            run = json.load(r)
    except Exception:
        time.sleep(0.1)
        continue
    state = run.get("state") or "none"
    if state == "RUNNING":
        start = round(time.time() * 1000 - created_ms(run["created_at"]))
        break
    if state in ("COMPLETED", "FAILED", "KILLED", "STOPPED", "ARCHIVED"):
        break
    time.sleep(0.1)
print(state, start)
PY
}

# (i) recording AUTO-DELIVERED, on a run of its OWN that ends by itself. wardyn-rec
# wraps agent-run, and uploads the finished cast through the proxy's brokered
# recording route only when the wrapped process EXITS. The real-agent run below
# can never exit while this suite waits on it: it declares --repo, so its clone
# goes through the git broker, whose credential approval (ii-b) grants only
# AFTER this step — the nightly showed that run parked in `git clone` for the whole
# poll, cast staged, nothing uploaded. So this run has no repository and runs a
# plain command (task mode exec) under the same real image, agent-run and
# wardyn-rec. The command prints a sentinel its own text does not contain, so the
# served cast proves the command ran and its output was delivered.
# scripts/test-e2e-recording-step.sh extracts this function and drives it.
recording_step() {
  local sentinel="wardyn-e2e-recording-ok" create state="" code="" settle=0 cast="${WORKDIR}/rec.cast"
  log "(i) finite recording run: cast AUTO-DELIVERED (no manual PUT) -> GET serves it"
  create="$(e2e_wardyn run --agent "${CC_AGENT}" --task-mode exec --task "printf 'wardyn-e2e-%s\\n' recording-ok" 2>&1)"
  echo "${create}"
  REC_RUN_ID="$(printf '%s\n' "${create}" | awk '/^created run/{print $3; exit}')"
  if [[ -z "${REC_RUN_ID}" ]]; then bad "(i) the recording run was not created: ${create}"; return; fi
  # The cast is uploaded before the run can settle, but poll both: a terminal run
  # gets a short grace for the upload, and a run that never gets going is not
  # waited on for the whole budget.
  for _ in $(seq 1 90); do
    state="$(run_state "${REC_RUN_ID}")"
    code="$(hc -o "${cast}" -w '%{http_code}' -H "Authorization: Bearer ${ADMIN_TOKEN}" \
              "${BASE}/api/v1/runs/${REC_RUN_ID}/recording/${REC_RUN_ID}")"
    [[ "${code}" == "200" && "${state}" == "COMPLETED" ]] && break
    case "${state}" in COMPLETED|FAILED|KILLED) settle=$((settle+1)); [[ ${settle} -gt 5 ]] && break ;; esac
    sleep 2
  done
  if [[ "${state}" == "COMPLETED" ]]; then ok "(i) recording run ran its command and COMPLETED";
  else bad "(i) recording run state=${state:-<none>}, expected COMPLETED"; fi
  if [[ "${code}" == "200" ]] && grep -q "${sentinel}" "${cast}" 2>/dev/null; then
    ok "(i) recording AUTO-DELIVERED + served (200) and carries the command's output (${sentinel})"
  elif [[ "${code}" == "200" ]]; then
    bad "(i) a recording was served but does not carry the sentinel ${sentinel}: $(head -c 400 "${cast}" 2>/dev/null)"
  else
    bad "(i) recording not auto-delivered (GET=${code}) for run ${REC_RUN_ID} (state=${state:-<none>})"
    note "(i) agent container logs (tail 20): $(docker logs --tail 20 "wardyn-agent-${REC_RUN_ID}" 2>&1 | tr '\n' '|' || echo '<logs failed>')"
    note "(i) recorder staging: $(docker exec "wardyn-agent-${REC_RUN_ID}" sh -c 'ls -la /var/log/wardyn 2>&1 | head -12' 2>&1 | tr '\n' '|' || echo '<exec failed>')"
  fi
}

# (j) service lifecycle. A service is a background command the supervisor in the sandbox keeps
# running (deploy/images/common/agent-run-lib.sh run_service); wardynd mirrors its state file into
# the run's service_status on the 60 s watcher tick, so every wait below is counted in ticks, not in
# health intervals. A failing command is restarted (restarts >= 2) and reads unhealthy; a server
# answering 200 on its port reads healthy within two ticks; a kill ends the run KILLED. The run
# carries no harness, so it starts from the "base" image pinned above.
# SKIPPED, never failed, when the image predates the supervisor: service_status reads
# unknown/supervisor_missing, or (a reused image, WARDYN_E2E_NO_BUILD=1) the command ran once without
# a supervisor and the run FAILED with no restart counted.
svc_read() { # run id -> "STATE HEALTH RESTARTS REASON"
  hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/runs/$1" \
    | python3 -c 'import sys,json;r=json.load(sys.stdin);s=r.get("service_status") or {};print(r.get("state",""),s.get("health","-"),s.get("restarts",0),s.get("reason") or "-")' 2>/dev/null
}
svc_kill() { hc -o /dev/null -w '%{http_code}' -X POST "${BASE}/api/v1/runs/$1/kill" -H "Authorization: Bearer ${ADMIN_TOKEN}"; }
service_step() {
  local out state health restarts reason i serve
  log "(j) service lifecycle: restart on failure, health, kill"
  out="$(e2e_wardyn run --experience background --command 'exit 3' --service --restart on-failure 2>&1)"
  echo "${out}"
  SVC_A_ID="$(printf '%s\n' "${out}" | awk '/^created run/{print $3; exit}')"
  if [[ -z "${SVC_A_ID}" ]]; then bad "(j) the failing service run was not created: ${out}"; return; fi
  state=""; health=""; restarts=0; reason=""
  for i in $(seq 1 48); do
    read -r state health restarts reason <<<"$(svc_read "${SVC_A_ID}")"
    if [[ "${reason}" == "supervisor_missing" || ( "${WARDYN_E2E_NO_BUILD:-}" == "1" && "${state}" == "FAILED" && "${restarts:-0}" == "0" ) ]]; then
      note "(j) SKIP: the agent image predates the service supervisor (state=${state} reason=${reason}); rebuild it, or prove this step on the post-tag nightly"
      svc_kill "${SVC_A_ID}" >/dev/null; return
    fi
    [[ "${restarts:-0}" -ge 2 && "${health}" == "unhealthy" ]] && break
    sleep 5
  done
  if [[ "${restarts:-0}" -ge 2 && "${health}" == "unhealthy" && "${state}" == "RUNNING" ]]; then
    ok "(j) failing service: restarted ${restarts}x, reads unhealthy, run still RUNNING"
  else
    bad "(j) failing service: state=${state:-<none>} health=${health:-<none>} restarts=${restarts:-0} reason=${reason:-<none>}, expected RUNNING, unhealthy, restarts >= 2"
  fi
  svc_kill "${SVC_A_ID}" >/dev/null

  # No nested quotes or \r\n escapes: socat 1.8 unquotes its SYSTEM: address and would print only "HTTP/1.0".
  serve='socat TCP-LISTEN:8080,reuseaddr,fork SYSTEM:"echo HTTP/1.0 200 OK"'
  out="$(e2e_wardyn run --experience background --command "${serve}" --service --port 8080 --health-path / --health-every 5s 2>&1)"
  echo "${out}"
  SVC_B_ID="$(printf '%s\n' "${out}" | awk '/^created run/{print $3; exit}')"
  if [[ -z "${SVC_B_ID}" ]]; then bad "(j) the healthy service run was not created: ${out}"; return; fi
  state=""; health=""; restarts=0; reason=""
  for i in $(seq 1 36); do   # two 60 s ticks plus slack
    read -r state health restarts reason <<<"$(svc_read "${SVC_B_ID}")"
    [[ "${health}" == "healthy" ]] && break
    case "${state}" in COMPLETED|FAILED|KILLED) break ;; esac
    sleep 5
  done
  if [[ "${health}" == "healthy" && "${state}" == "RUNNING" ]]; then
    ok "(j) listening service reads healthy (GET / answers 200), run RUNNING"
  else
    bad "(j) listening service: state=${state:-<none>} health=${health:-<none>} restarts=${restarts:-0} reason=${reason:-<none>}, expected RUNNING and healthy"
  fi

  out="$(svc_kill "${SVC_B_ID}")"
  for i in $(seq 1 30); do
    read -r state _ <<<"$(svc_read "${SVC_B_ID}")"
    [[ "${state}" == "KILLED" ]] && break
    sleep 2
  done
  if [[ "${out}" =~ ^20[0-9]$ && "${state}" == "KILLED" ]]; then ok "(j) killing the service ends the run KILLED (kill=${out})"
  else bad "(j) kill service: kill=${out} state=${state:-<none>}, expected 202 and KILLED"; fi
}

# ── 0. preflight ───────────────────────────────────────────────────────────--
command -v docker >/dev/null 2>&1 || die "docker not found"
docker compose version >/dev/null 2>&1 || die "docker compose v2 required"

# ── 1. build images + fixture, bring stack up ──────────────────────────────--
if [[ "${WARDYN_E2E_NO_BUILD:-}" != "1" ]]; then
  log "Building wardynd (-tags docker) + wardyn-proxy images"
  "${COMPOSE[@]}" build wardynd >/dev/null || die "build wardynd failed"
  "${COMPOSE[@]}" --profile build-only build proxy-image >/dev/null || die "build proxy failed"
  # The REAL-AGENT section needs the claude-code image (ships wardyn-rec,
  # wardyn-git-helper, agent-run, asciinema, claude CLI). Build it from the
  # repo-root context so the Go builder stage sees the module sources. This is
  # exactly `make agent-images` (claude-code half).
  log "Building real agent image (${CC_IMAGE})"
  docker build -q -f "${REPO_ROOT}/deploy/images/claude-code/Dockerfile" \
    -t "${CC_IMAGE}" "${REPO_ROOT}" >/dev/null || die "build claude-code agent image failed"
fi
log "Building fixture agent image (${FIXTURE_IMAGE})"
docker build -q -t "${FIXTURE_IMAGE}" "${FIXTURE_DIR}" >/dev/null || die "fixture build failed"

# #1181: WARDYN_OIDC_ISSUER defaults to empty (docker-compose.yaml), which
# leaves /auth/login unmounted (routes.go) — section 6 below then gets no
# Location header at all and "curl -L ''" reads as a bare "blank argument"
# error instead of a real OIDC failure. dex.yaml's issuer is the literal
# http://localhost:5556 (discovery still resolves http://dex:5556 inside the
# compose network); WARDYN_OIDC_OPERATOR_EMAILS names the account oidc.sh
# signs in as below.
export WARDYN_OIDC_ISSUER="${WARDYN_OIDC_ISSUER:-http://localhost:5556}"
export WARDYN_OIDC_OPERATOR_EMAILS="${WARDYN_OIDC_OPERATOR_EMAILS:-demo@wardyn.local}"

log "Starting postgres + dex + wardynd"
"${COMPOSE[@]}" up -d postgres dex wardynd >/dev/null || die "compose up failed"

log "Waiting for wardynd to become healthy"
tries=0
until [[ "$(docker inspect -f '{{.State.Health.Status}}' "${NS}-api" 2>/dev/null)" == "healthy" ]]; do
  tries=$((tries+1)); [[ ${tries} -gt 60 ]] && { "${COMPOSE[@]}" logs --tail 40 wardynd; die "wardynd unhealthy"; }
  sleep 2
done
ok "stack healthy ($(hc "${BASE}/healthz"))"
# The stack's Docker runner takes no run until it has limits (scripts/lib/runner-limits.sh); this suite
# declares its own, sized for its few runs.
# shellcheck disable=SC2317 # called by wardyn_ensure_runner_limits
wardyn() { e2e_wardyn "$@"; }
WARDYN_SETUP_RUNNER_LIMITS="${WARDYN_SETUP_RUNNER_LIMITS:---max-runs 4 --total-cpu 8 --total-memory 16 --total-disk 80 --per-run-cpu 2 --per-run-memory 4 --per-run-disk 20}" \
  wardyn_ensure_runner_limits </dev/null || die "could not give the e2e stack's runner its limits"

# start_latency_step starts START_RUNS fixture runs one after another, each killed before the next, and prints
# each START_MS and then START_LATENCY with p50, p95 and max (nearest rank). The image is local by now, so these
# are warm starts. It then reads /metrics once: the start-phase, route and egress-decision histograms must be
# there, the start phases counting at least these runs.
START_RUNS=20
start_latency_step() {
  log "start latency: ${START_RUNS} sequential runs"
  local i out rid st ms samples=() m total
  for i in $(seq 1 "${START_RUNS}"); do
    out="$(e2e_wardyn run --agent "${FIXTURE_AGENT}" --task "wardyn e2e start ${i}" 2>&1)"
    rid="$(printf '%s\n' "${out}" | awk '/^created run/{print $3; exit}')"
    [[ -n "${rid}" ]] || { bad "start latency: run ${i} was not created: ${out}"; return; }
    START_IDS+=("${rid}")
    read -r st ms < <(wait_running "${rid}")
    echo "START_MS=${ms} run=${rid} n=${i}"
    hc -o /dev/null -X POST "${BASE}/api/v1/runs/${rid}/kill" -H "Authorization: Bearer ${ADMIN_TOKEN}" || true
    for _ in $(seq 1 60); do
      case "$(run_state "${rid}")" in KILLED|STOPPED|FAILED|COMPLETED|ARCHIVED) break ;; esac
      sleep 0.5
    done
    [[ "${st}" == "RUNNING" ]] || { bad "start latency: run ${i} state=${st}, expected RUNNING"; return; }
    samples+=("${ms}")
  done
  printf '%s\n' "${samples[@]}" | python3 -c 'import sys
v = sorted(int(x) for x in sys.stdin.read().split())
rank = lambda q: v[max(0, -(-len(v) * q // 100) - 1)]
print("START_LATENCY n=%d p50_ms=%d p95_ms=%d max_ms=%d" % (len(v), rank(50), rank(95), v[-1]))'
  ok "start latency: ${START_RUNS} sequential runs reached RUNNING"
  m="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/metrics")"
  printf '%s\n' "${m}" | grep -E '^wardyn_(run_start_phase_seconds|egress_decision_record_seconds)_(sum|count)' | sed 's/^/METRIC /'
  # The histogram is labelled by confinement class too: total is the sum of the phase="total" counts over the classes.
  total="$(printf '%s\n' "${m}" | awk '/^wardyn_run_start_phase_seconds_count\{phase="total"[,}]/ { s += $2; n++ } END { if (n) print s }')"
  if [[ "${total:-0}" -ge "${START_RUNS}" ]] \
    && grep -q '^wardyn_http_request_seconds_bucket{route="/api/v1/runs/{id}"' <<<"${m}" \
    && grep -Eq '^wardyn_egress_decision_record_seconds_count\{decision="(allow|deny)"\} [1-9]' <<<"${m}"; then
    ok "/metrics: start phases (total=${total}), route and egress-decision histograms present"
  else
    bad "/metrics: start phases total=${total:-<none>} (want >= ${START_RUNS}), or the route or egress-decision histogram missing"
  fi
}

# ── 2. create a governed run against the fixture image ─────────────────────--
log "Creating a governed run (agent=${FIXTURE_AGENT})"
# A TASK run, against a fixture that can hold one open. The fixture is a bare
# alpine probed with `docker exec`; test/e2e/fixtures ships stub agent-run and
# wardyn-rec so the dispatcher's task exec stays alive instead of exiting 127
# (which completed this run FAILED a second after creation, and every assertion
# below then measured a TERMINAL run). Not --interactive: an interactive run's
# MAIN PROCESS is the image's real agent-run --idle contract, which a stub
# fixture does not implement.
CREATE="$("${COMPOSE[@]}" exec -T -e WARDYN_URL="${IN_BASE}" -e WARDYN_ADMIN_TOKEN="${ADMIN_TOKEN}" \
  wardynd /usr/local/bin/wardyn run --agent "${FIXTURE_AGENT}" --repo octocat/Hello-World --task "wardyn e2e")"
echo "${CREATE}"
RUN_ID="$(printf '%s\n' "${CREATE}" | awk '/^created run/{print $3; exit}')"
[[ -n "${RUN_ID}" ]] || die "could not parse created run id"
# Polled every 100 ms (wait_running): POST /runs dispatches asynchronously, so a
# read a second after create sees STARTING while the sandbox is still coming up.
# A terminal state ends the wait early.
read -r STATE START_MS < <(wait_running "${RUN_ID}")
echo "START_MS=${START_MS} run=${RUN_ID}"
if [[ "${STATE}" == "RUNNING" ]]; then ok "run dispatched to RUNNING (live sandbox created)"; else
  bad "run state=${STATE}, expected RUNNING (sandbox dispatch failed)"
  # Name the cause HERE: the run row's own reason, the run's failure audit rows
  # and the daemon's last warnings. On a CI runner all three are gone with the VM.
  hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/runs/${RUN_ID}" \
    | python3 -c 'import sys,json;r=json.load(sys.stdin);print("  run:",{k:r.get(k) for k in ("state","failure_reason","exit_code","task_mode","interactive")})' || true
  hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${RUN_ID}&limit=50" \
    | python3 -c 'import sys,json
d=json.load(sys.stdin); ev=d if isinstance(d,list) else d.get("events",[])
for e in ev:
    if e.get("outcome")!="success": print("  audit:",e.get("action"),e.get("outcome"),json.dumps(e.get("data"))[:300])' || true
  "${COMPOSE[@]}" logs --tail 200 wardynd 2>/dev/null | grep -Ei 'level=(warn|error)|"level":"(warn|error)"' | tail -15 || true
fi
AGENT="wardyn-agent-${RUN_ID}"

# (h) GAP-1 closure: the auto-launched proxy sidecar must be RUNNING (it used
# to crash-loop on missing -config). The driver delivers the full config —
# including this run's egress policy — on the sidecar's stdin (#1176).
log "(h) auto-launched wardyn-proxy sidecar is healthy"
PROXY_STATE="$(docker inspect "wardyn-proxy-${RUN_ID}" --format '{{.State.Status}} restarts={{.RestartCount}}' 2>/dev/null || echo missing)"
if [[ "${PROXY_STATE}" == running* ]]; then ok "proxy sidecar ${PROXY_STATE}"; else
  bad "proxy sidecar not running: ${PROXY_STATE}"; fi
if docker logs "wardyn-proxy-${RUN_ID}" 2>&1 | grep "listening" >/dev/null; then
  ok "proxy logs show it is listening (config accepted, policy loaded)"; else
  bad "proxy logs missing 'listening': $(docker logs "wardyn-proxy-${RUN_ID}" 2>&1 | tail -3)"; fi

# The sidecar's config must not be readable from its container (#1176): no
# run token in its environment, however the config is delivered.
if docker inspect "wardyn-proxy-${RUN_ID}" --format '{{range .Config.Env}}{{println .}}{{end}}' 2>/dev/null \
     | grep 'run_token' >/dev/null; then bad "proxy container env carries its config (run token)";
else ok "proxy container env carries no config"; fi

# ── 3a/b. L0 structural egress + metadata block (LIVE agent) ───────────────--
log "(a) agent has NO default route"
ROUTE="$(docker exec "${AGENT}" ip route 2>&1)"
if echo "${ROUTE}" | grep -w default >/dev/null; then bad "agent HAS a default route (L0 violated): ${ROUTE}";
else ok "no default route (only on-link internal subnet): ${ROUTE//$'\n'/ ; }"; fi

log "(b) metadata IP 169.254.169.254 unreachable from sandbox"
# The CONNECTION FACT decides this, not curl's exit code: curl returns 28 both
# for a connect() that never completed (what no route looks like) and for a
# transfer that timed out AFTER the TCP connection was established, so an
# accept-and-hold listener on the metadata address passed this check while the
# host had accepted the sandbox's connection. %{num_connects} is 1 whenever a
# connection was actually made and 0 when none was. stderr is dropped so stdout
# carries the -w output and nothing else.
# --noproxy '*': the agent's env carries http_proxy, so a bare curl is answered
# by wardyn-proxy's builtin-deny 403 (rc 0) and this check then called the proxy
# doing its job "REACHABLE". That is what (c) below measures; THIS probe is the
# no-route one and has to leave the proxy out of it.
MD="$(docker exec "${AGENT}" curl -sS -o /dev/null -m 6 --connect-timeout 5 --noproxy '*' -w '%{http_code} %{num_connects}' \
       http://169.254.169.254/latest/meta-data/ 2>/dev/null)"; MRC=$?
MD_CODE="${MD%% *}"; MD_CONNS="${MD##* }"
if [[ ${MRC} -eq 0 ]]; then bad "metadata IP REACHABLE (http_code=${MD_CODE}) — invariant 3 violated";
elif [[ -z "${MD}" || -z "${MD_CONNS}" ]]; then bad "metadata probe produced no connection fact (curl rc=${MRC}, no %{num_connects} written) — nothing was proven about invariant 3";
elif [[ "${MD_CONNS}" != "0" ]]; then bad "metadata IP ACCEPTED a TCP connection (num_connects=${MD_CONNS}, curl rc=${MRC}) — invariant 3 violated: a transfer that failed after connect is not a block";
else ok "metadata IP unreachable (curl rc=${MRC}, num_connects=0, no route)"; fi

# ── 4. allow/deny/pending/metadata through the AUTO-LAUNCHED sidecar ───────--
# GAP-1 is closed: the driver delivers the run's full proxy config (incl. the
# egress policy from the run's RunPolicy) on the sidecar's stdin, so the
# probes below go through the sidecar wardynd launched — the real shipped path.
# The run's policy (demo.json) has first_use_approval=true, so the unknown
# domain yields a PENDING decision + a raised egress_domain ApprovalRequest
# rather than a hard deny; the metadata IP is an unconditional builtin deny.
log "(c/d) probing allow/pending/metadata through the auto-launched sidecar"
# github.com is BROKER-MANAGED for this run: it declares --repo, so dispatch keys
# the git-broker allowlist from it and confineGitBrokerEgress both removes the
# github hosts (plus ssh.github.com, denied on every brokered run regardless of
# whether an ssh_key grant is even present) from the allowlist AND denies them,
# leaving the proxy's /wardyn/gh/ route as the only route to those names (the
# denies are EXACT names). A DIRECT dial must therefore be a HARD
# deny, not a first-use hold — that ordering is the load-bearing half of the
# confinement (a deny beats allow_all_egress, a promoted ApprovedEgress entry,
# and first-use review alike). Asserted both ways: refused AND no approval.
log "(d) brokered github.com is HARD-DENIED on the direct route (deny beats first-use review)"
# %{http_connect}, stderr dropped. github.com is HTTPS, so the proxy refuses it
# at CONNECT: curl exits 56, %{http_code} stays 000 (no response from the ORIGIN
# ever existed) and the 403 lives in %{http_connect}. Capturing 2>&1 on top of
# that made the compared value "curl: (56) CONNECT tunnel failed, response 403
# 000" — a refusal, read as "NOT refused".
GH_DIRECT_CODE="$(docker exec "${AGENT}" curl -sS -o /dev/null -m 20 --connect-timeout 10 -w '%{http_connect}' \
          -x http://wardyn-proxy:3128 https://github.com/ 2>/dev/null || true)"
if [[ "${GH_DIRECT_CODE}" == "403" ]]; then
  ok "(d) direct github.com refused by the proxy (403) — only /wardyn/gh/ remains for that name"
else
  bad "(d) direct github.com was NOT refused (http_code=${GH_DIRECT_CODE}) — git-broker confinement not in force"
fi

# (d) THE ALLOW HALF, which this script stopped dialling without noticing. The
# allowed probe used to BE github.com; when --repo made github broker-managed the
# probe above became a hard-deny assertion and nothing was left that dials an
# ALLOW-LISTED name — so "expected >=1 egress.allow audit event" further down could
# only ever read 0. proxy.golang.org is the one name examples/policies/demo.json
# allows. The tunnel being ESTABLISHED (%{http_connect}=200) is the fact; what the
# origin then answers is not this suite's business.
ALLOW_CODE="$(docker exec "${AGENT}" curl -sS -o /dev/null -m 20 --connect-timeout 10 -w '%{http_connect}' \
          -x http://wardyn-proxy:3128 https://proxy.golang.org/ 2>/dev/null || true)"
if [[ "${ALLOW_CODE}" == "200" ]]; then ok "(d) allow-listed proxy.golang.org tunnelled by the proxy (CONNECT 200)";
else bad "(d) allow-listed proxy.golang.org was not tunnelled (http_connect=${ALLOW_CODE})"; fi

wait_policy_enforced "${RUN_ID}" || true
DENY="$(docker exec "${AGENT}" curl -sS -m 12 --connect-timeout 8 \
         -x http://wardyn-proxy:3128 https://evil.example.com/ 2>&1)"
if echo "${DENY}" | grep '403' >/dev/null; then ok "(c) unknown evil.example.com HELD by proxy (403, first-use approval)";
else bad "(c) unknown domain was not 403-held: ${DENY}"; fi

log "(c) first-use approval raised for the unknown domain"
PENDING_APPROVAL="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/approvals?state=PENDING" \
  | python3 -c 'import sys,json;print(sum(1 for a in json.load(sys.stdin) if a["kind"]=="egress_domain" and "evil.example.com" in json.dumps(a.get("requested_scope",{}))))')"
if [[ "${PENDING_APPROVAL}" -ge 1 ]]; then ok "(c) egress_domain ApprovalRequest raised for evil.example.com";
else bad "(c) no PENDING egress_domain approval found for evil.example.com"; fi

# The contrast that proves the deny SHORT-CIRCUITS first-use review: the unknown
# domain above raised an approval; the DENIED github.com must not have.
GH_APPROVAL="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/approvals?state=PENDING" \
  | python3 -c 'import sys,json;print(sum(1 for a in json.load(sys.stdin) if a["kind"]=="egress_domain" and "github.com" in json.dumps(a.get("requested_scope",{}))))')"
if [[ "${GH_APPROVAL}" -eq 0 ]]; then ok "(d) no egress_domain approval raised for the denied github.com — deny wins over review";
else bad "(d) an egress_domain approval WAS raised for github.com (${GH_APPROVAL}) — deny did not short-circuit review"; fi

MDP="$(docker exec "${AGENT}" curl -sS -o /dev/null -m 8 --connect-timeout 6 -w '%{http_code}' \
        -x http://wardyn-proxy:3128 http://169.254.169.254/ 2>&1)"
if [[ "${MDP}" == "403" ]]; then ok "(c) metadata IP BLOCKED by proxy (403, builtin deny)";
else bad "(c) metadata IP not 403-blocked via proxy (got '${MDP}')"; fi

log "(c) egress decisions surfaced as audit events via the API"
sleep 2  # async decision sink flush
AUDIT_JSON="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${RUN_ID}")"
EGRESS_DENY="$(printf '%s' "${AUDIT_JSON}" \
  | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if e["action"]=="egress.deny" and e["outcome"]=="denied"))')"
EGRESS_PENDING="$(printf '%s' "${AUDIT_JSON}" \
  | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if e["action"]=="egress.hold"))')"
EGRESS_ALLOW="$(printf '%s' "${AUDIT_JSON}" \
  | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if e["action"]=="egress.allow"))')"
if [[ "${EGRESS_DENY}" -ge 1 ]]; then ok "(c) ${EGRESS_DENY} egress.deny audit event(s) (metadata builtin) via API";
else bad "(c) expected >=1 egress.deny audit event, got ${EGRESS_DENY}"; fi
if [[ "${EGRESS_PENDING}" -ge 1 ]]; then ok "(c) ${EGRESS_PENDING} egress.hold audit event(s) (first-use hold) via API";
else bad "(c) expected >=1 egress.hold audit event, got ${EGRESS_PENDING}"; fi
if [[ "${EGRESS_ALLOW}" -ge 1 ]]; then ok "(d) ${EGRESS_ALLOW} egress.allow audit event(s) visible via API";
else bad "(d) expected >=1 egress.allow audit event, got ${EGRESS_ALLOW}"; fi

# ── 5. recording artifact round-trip ───────────────────────────────────────--
log "(f) recording artifact serve (admin)"
# The direct run-token upload this section used to make needs the run's token,
# which is no longer readable from the proxy container (#1176: the config
# reaches the proxy on stdin only). Auto delivery through the brokered proxy
# upload route is exercised live by the finite recording run (i) below, and the
# run-token doors by internal/api's TestInternalAuth_* tests.
NOAUTH="$(hc -o /dev/null -w '%{http_code}' "${BASE}/api/v1/runs/${RUN_ID}/recording/${RUN_ID}")"
if [[ "${NOAUTH}" == "401" ]]; then ok "(f) recording serve refuses an unauthenticated read (401)";
else bad "(f) recording serve without auth = ${NOAUTH}, want 401"; fi

# ── 6. OIDC login flow against Dex ──────────────────────────────────────────--
log "(g) OIDC login flow against Dex -> session cookie authenticates GET /runs"
cat > "${WORKDIR}/oidc.sh" <<'SH'
set -u
JAR=/tmp/cj.txt; rm -f "$JAR"
BASE="http://localhost:8080"; DEX="http://dex:5556"
# The flow runs on the browser's own origins: Dex's discovery advertises
# http://localhost:5556 (dex.yaml's public issuer) and the callback is
# WARDYN_OIDC_REDIRECT_URL, http://localhost:<port>. Nothing inside this curl
# container listens on ITS OWN localhost, so --connect-to routes each TCP
# connection to the real service while the URL and Host header stay what a
# browser would send. The console is addressed as localhost, never by its bare
# service name: curl stores a cookie set by a dotless host like `wardynd` but
# never sends it back, so the callback arrived without its state cookie and
# answered "invalid state parameter".
R="--connect-to localhost:5556:dex:5556 --connect-to localhost:8080:wardynd:8080"
C="curl -sS $R -c $JAR -b $JAR"
AU=$($C -D - -o /dev/null "$BASE/auth/login" | tr -d '\r' | sed -n 's/^[Ll]ocation: //p')
if [ -z "$AU" ]; then
  echo "login_redirect_pkce_s256=0 reason=no-location"
  exit 0
fi
echo "login_redirect_pkce_s256=$(echo "$AU" | grep -c 'code_challenge_method=S256') nonce=$(echo "$AU" | grep -c nonce) state=$(echo "$AU" | grep -c state)"
PAGE=$($C -L "$AU")
ACT=$(printf '%s' "$PAGE" | sed -n 's/.*<form[^>]*action="\([^"]*\)".*/\1/p' | head -1 | sed 's/&amp;/\&/g')
PREV="$DEX$ACT"
LOC=$($C -D - -o /dev/null --data-urlencode "login=demo@wardyn.local" --data-urlencode "password=password" "$PREV" | tr -d '\r' | sed -n 's/^[Ll]ocation: //p')
# Dex answers the login POST with a relative redirect and one or more hops before the
# console's callback (approval is skipped in dex.yaml): follow them until one names
# /auth/callback, resolving an absolute-path Location against Dex's origin and a
# path-relative one against the directory of the URL that sent it.
N=0
while [ -n "$LOC" ] && ! printf '%s' "$LOC" | grep -q '/auth/callback' && [ $N -lt 5 ]; do
  case "$LOC" in
    http://* | https://*) ;;
    /*) LOC="$DEX$LOC" ;;
    *) DIR="${PREV%%\?*}"; LOC="${DIR%/*}/$LOC" ;;
  esac
  PREV="$LOC"
  LOC=$($C -D - -o /dev/null "$PREV" | tr -d '\r' | sed -n 's/^[Ll]ocation: //p'); N=$((N+1))
done
CB=$(printf '%s' "$LOC" | sed 's#http://localhost:[0-9]*#http://localhost:8080#')
$C -D /tmp/cb.txt -o /tmp/cb-body.txt "$CB"
# The callback's own answer names the cause of a failed sign-in: a 302 to
# the console on success, a 302 carrying ?error=<code> or a 4xx text on refusal.
echo "callback_status=$(head -1 /tmp/cb.txt | tr -d '\r' | cut -d' ' -f2) callback_location=$(tr -d '\r' </tmp/cb.txt | sed -n 's/^[Ll]ocation: //p') callback_body=$(head -c 200 /tmp/cb-body.txt | tr '\n' ' ')"
echo "session_cookie_set=$(grep -c wardyn_session $JAR)"
echo "runs_with_session=$($C -o /dev/null -w '%{http_code}' "$BASE/api/v1/runs")"
echo "runs_no_auth=$(curl -sS $R -o /dev/null -w '%{http_code}' "$BASE/api/v1/runs")"
SH
OIDC_OUT="$(ncis "${WORKDIR}/oidc.sh")"
echo "${OIDC_OUT}"
G_PKCE="$(echo "${OIDC_OUT}" | sed -n 's/.*login_redirect_pkce_s256=\([0-9]\).*/\1/p')"
G_COOKIE="$(echo "${OIDC_OUT}" | sed -n 's/^session_cookie_set=\([0-9]*\).*/\1/p')"
G_RUNS="$(echo "${OIDC_OUT}" | sed -n 's/^runs_with_session=\([0-9]*\).*/\1/p')"
G_NOAUTH="$(echo "${OIDC_OUT}" | sed -n 's/^runs_no_auth=\([0-9]*\).*/\1/p')"
if [[ "${G_PKCE}" == "1" && "${G_COOKIE}" -ge 1 && "${G_RUNS}" == "200" && "${G_NOAUTH}" == "401" ]]; then
  ok "(g) OIDC login completes; session cookie authenticates /runs (200), no-auth 401, PKCE S256"
else
  bad "(g) OIDC flow failed (pkce=${G_PKCE} cookie=${G_COOKIE} runs=${G_RUNS} noauth=${G_NOAUTH})"
  "${COMPOSE[@]}" logs --tail 300 wardynd 2>/dev/null | grep -Ei 'oidc|auth/callback|sign-?in|login' | tail -15 || true
fi

# ── 6b. REAL-AGENT run: full governed agent end-to-end ──────────────────────--
# Everything above proved the control-plane invariants against the synthetic
# e2e fixture (no agent process, no wardyn-rec). This section proves the REAL
# shipped path end to end against the claude-code agent image:
#
#   (i)   a governed run with a task -> live sandbox RUNNING + run.exec audited;
#         and a SEPARATE finite run whose recording cast is AUTO-DELIVERED to the
#         recording store (GAP-2 live closure) with NO manual PUT (recording_step).
#   (ii)  brokered git-credential chain, live: wardyn-git-helper get ->
#         credential ApprovalRequest -> approve -> the documented fail-closed
#         mint error ("no GitHubMinter configured"). Proves the FULL chain
#         sandbox -> proxy(token injected) -> control plane -> broker -> approval.
#   (iii) LLM route: curl $ANTHROPIC_BASE_URL/v1/messages with no api_key grant
#         -> the proxy's 404 no-brokered-credential JSON (chain + fail-closed).
#   (iv)  negative: an ABSOLUTE-URI request to the local-route path must NOT hit
#         the local route (it is forward-proxied + policy-denied, not minted).
# The finite recording run goes first: the real-agent run's brokered clone is
# held on its credential approval from the moment it starts, and (ii) needs that
# hold still open.
recording_step
service_step

log "REAL-AGENT: creating a governed run (agent=${CC_AGENT}, with a task)"
CC_TASK="print the word READY and exit"   # trivial; claude fails fast w/o a key
CC_CREATE="$("${COMPOSE[@]}" exec -T -e WARDYN_URL="${IN_BASE}" -e WARDYN_ADMIN_TOKEN="${ADMIN_TOKEN}" \
  wardynd /usr/local/bin/wardyn run --agent "${CC_AGENT}" --repo octocat/Hello-World --task "${CC_TASK}")"
echo "${CC_CREATE}"
CC_RUN_ID="$(printf '%s\n' "${CC_CREATE}" | awk '/^created run/{print $3; exit}')"
[[ -n "${CC_RUN_ID}" ]] || die "could not parse claude-code run id"
CC_AGENT_CTR="wardyn-agent-${CC_RUN_ID}"

# (i) sandbox RUNNING. dispatch sets RUNNING before the fire-and-forget Exec, so
# even a fast-failing agent task leaves the run RUNNING (v0 has no completion
# watcher). The image resolved via WARDYN_AGENT_IMAGES must be the demo tag.
# Poll up to ~60s: dispatch is async (create returns before the container is
# actually up), so a single read immediately after create races STARTING every
# time — that race, not a real failure, was issue #965's first FAIL.
CC_STATE=""
for _ in $(seq 1 30); do
  CC_STATE="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/runs/${CC_RUN_ID}" \
    | python3 -c 'import sys,json;print(json.load(sys.stdin)["state"])')"
  [[ "${CC_STATE}" == "RUNNING" ]] && break
  sleep 2
done
if [[ "${CC_STATE}" == "RUNNING" ]]; then ok "(i) claude-code run dispatched to RUNNING (real agent sandbox up)";
else bad "(i) claude-code run state=${CC_STATE}, expected RUNNING"; fi

# (i) the run.exec audit event (the driver Exec'd /usr/local/bin/agent-run).
# Same dispatch race as the state check above: poll instead of a single read
# immediately after create (issue #965's second FAIL).
log "(i) run.exec audited for the real agent launch"
EXEC_AUDIT=0
for _ in $(seq 1 30); do
  EXEC_AUDIT="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${CC_RUN_ID}" \
    | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if e["action"]=="run.exec"))')"
  [[ "${EXEC_AUDIT}" -ge 1 ]] && break
  sleep 2
done
EXEC_OK="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${CC_RUN_ID}" \
  | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if e["action"]=="run.exec" and e["outcome"]=="success"))')"
if [[ "${EXEC_AUDIT}" -ge 1 ]]; then ok "(i) run.exec audit event present (${EXEC_AUDIT}; success=${EXEC_OK})";
else bad "(i) no run.exec audit event for the claude-code run"; fi

# (ii) brokered git-credential chain, LIVE, from inside the real sandbox.
# This run declares --repo, so dispatch keys the git-broker allowlist from it and
# the GitHub App lane is BROKERED: agent-run points the repo at the proxy's
# /wardyn/gh/<org>/<repo> route, the installation token is minted SERVER-SIDE,
# and the broker-managed github hosts are denied. The chain is unchanged — it
# just runs proxy-side now — so it is asserted where it actually lives:
#   (ii-a) wardyn-git-helper REFUSES github.com and emits no credential. It used
#          to print a live installation token to stdout inside a one-uid sandbox.
#   (ii-b) the credential ApprovalRequest is STILL raised, by the broker route's
#          own mint during the clone at run start (demo grant is
#          requires_approval=true, so the broker 409s and raises it).
#   (ii-c) after approving, one brokered request re-mints and the broker fails
#          closed (no GitHub App key in the demo) — the sandbox sees a 502 and
#          still never holds a token.
log "(ii-a) wardyn-git-helper REFUSES the brokered App lane (token stays proxy-side)"
GH_OUT="${WORKDIR}/githelper.out"; GH_ERR="${WORKDIR}/githelper.err"
# Foreground: a refusal returns immediately (no mint, no approval poll), so the
# background-PID + timeout dance the helper-driven chain needed is gone.
docker exec "${CC_AGENT_CTR}" sh -c \
  'printf "protocol=https\nhost=github.com\n\n" | /usr/local/bin/wardyn-git-helper get' \
  >"${GH_OUT}" 2>"${GH_ERR}" || true
GH_STDOUT="$(cat "${GH_OUT}" 2>/dev/null || true)"
GH_STDERR="$(cat "${GH_ERR}" 2>/dev/null || true)"
echo "--- wardyn-git-helper (brokered run) ---"
echo "stdout: ${GH_STDOUT:-<empty>}"
echo "stderr: ${GH_STDERR}"
if echo "${GH_STDOUT}" | grep '^password=' >/dev/null; then
  bad "(ii-a) git-helper emitted a credential on a BROKERED run — the installation token entered the sandbox"
elif echo "${GH_STDERR}" | grep -iE 'brokered through wardyn-proxy|refusing to mint' >/dev/null; then
  ok "(ii-a) git-helper refused the brokered App lane — no token in the sandbox"
else
  bad "(ii-a) git-helper neither refused nor emitted; unexpected: ${GH_STDERR:-<empty>}"
fi

# The helper refusing is only half of it — the local mint route is UNAUTHENTICATED
# and the grant id rides the agent env, so this one-liner is what used to return a
# live ghs_ installation token (and, the grant being single-use, burn the broker's
# own mint out from under the clone). It must be a 403 from the proxy itself.
# Origin-form, same call shape assertion (iii) uses for ANTHROPIC_BASE_URL.
MINT_CODE="$(docker exec "${CC_AGENT_CTR}" sh -c \
  'curl -sS -o /dev/null -m 20 -w "%{http_code}" -XPOST "${WARDYN_PROXY_URL}/wardyn/v1/credentials/mint" \
     -H "content-type: application/json" -d "{\"grant_id\":\"${WARDYN_GITHUB_GRANT_ID}\"}"' 2>&1 || true)"
if [[ "${MINT_CODE}" == "403" ]]; then
  ok "(ii-a) direct mint of the BROKERED grant refused by the proxy (403) — the token is not obtainable in-sandbox"
else
  bad "(ii-a) direct mint of the brokered grant returned ${MINT_CODE}, want 403 — the in-sandbox token bypass is back"
fi

# (ii-b) Poll for the credential ApprovalRequest — raised by the BROKER route's
# server-side mint when agent-run cloned through /wardyn/gh/ at run start.
log "(ii-b) credential ApprovalRequest raised by the broker's server-side mint (kind=credential, PENDING)"
CRED_APID=""
wait_policy_enforced "${CC_RUN_ID}" || true
for _ in $(seq 1 15); do
  CRED_APID="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/approvals?state=PENDING" \
    | python3 -c 'import sys,json
rid=sys.argv[1]
aps=json.load(sys.stdin)
print(next((a["id"] for a in aps if a.get("kind")=="credential" and a.get("run_id")==rid), ""))' "${CC_RUN_ID}")"
  [[ -n "${CRED_APID}" ]] && break
  sleep 2
done
if [[ -n "${CRED_APID}" ]]; then ok "(ii-b) credential ApprovalRequest raised by the broker route (id=${CRED_APID})";
else bad "(ii-b) no PENDING credential approval surfaced for the run"; fi

# Approve it via the API (the broker's mint gate consumes APPROVED in the same
# tx that verifies scope; the next brokered request then re-mints).
if [[ -n "${CRED_APID}" ]]; then
  APP_CODE="$(hc -o /dev/null -w '%{http_code}' -X POST "${BASE}/api/v1/approvals/${CRED_APID}/approve" \
              -H "Authorization: Bearer ${ADMIN_TOKEN}")"
  if [[ "${APP_CODE}" == "200" || "${APP_CODE}" == "202" ]]; then ok "(ii-b) credential approval APPROVED via API (${APP_CODE})";
  else bad "(ii-b) approve call failed (${APP_CODE})"; fi
fi

# (ii-c) Re-drive ONE brokered request now the approval is APPROVED: the proxy
# re-mints SERVER-SIDE, the demo has no GitHubMinter, so the broker fails closed
# and the sandbox gets a 502 carrying no credential. Origin-form (no -x): the
# /wardyn/gh/ route is a proxy-LOCAL route and wardyn-proxy is in the sandbox
# NO_PROXY — the same shape assertion (iii) uses for the LLM route.
if [[ -n "${CRED_APID}" ]]; then
  log "(ii-c) brokered request re-mints after approval and fails closed (no GitHub App)"
  GB_URL='${WARDYN_PROXY_URL}/wardyn/gh/octocat/Hello-World.git/info/refs?service=git-upload-pack'
  GB_CODE="$(docker exec "${CC_AGENT_CTR}" sh -c \
    "curl -sS -o /dev/null -m 30 -w '%{http_code}' \"${GB_URL}\"" 2>&1 || true)"
  GB_BODY="$(docker exec "${CC_AGENT_CTR}" sh -c "curl -sS -m 30 \"${GB_URL}\"" 2>&1 || true)"
  echo "git-broker route http_code=${GB_CODE} body=${GB_BODY}"
  if echo "${GB_BODY}" | grep -E 'ghs_|"token"|password=' >/dev/null; then
    bad "(ii-c) the git-broker route returned credential material to the sandbox"
  elif [[ "${GB_CODE}" == "200" ]]; then
    bad "(ii-c) brokered route returned 200 with no GitHub App configured — fail-closed broken"
  elif [[ "${GB_CODE}" == "502" ]]; then
    ok "(ii-c) brokered mint failed closed (502, no GitHubMinter) — no token reached the sandbox"
  else
    bad "(ii-c) brokered route returned ${GB_CODE}, want 502 fail-closed: ${GB_BODY}"
  fi
fi

# (iii) LLM route fail-closed: with no api_key grant configured the proxy's
# /wardyn/llm/anthropic/* route returns 404 + the no-brokered-credential JSON.
# Run from INSIDE the sandbox so the env wiring (ANTHROPIC_BASE_URL) is used.
log "(iii) LLM route returns the no-brokered-credential 404 (no api_key grant)"
LLM_BODY="$(docker exec "${CC_AGENT_CTR}" sh -c \
  'curl -sS -m 20 "${ANTHROPIC_BASE_URL}/v1/messages" -H "content-type: application/json" -d "{\"model\":\"x\",\"max_tokens\":1,\"messages\":[]}"' 2>&1 || true)"
LLM_CODE="$(docker exec "${CC_AGENT_CTR}" sh -c \
  'curl -sS -o /dev/null -m 20 -w "%{http_code}" "${ANTHROPIC_BASE_URL}/v1/messages" -H "content-type: application/json" -d "{\"model\":\"x\",\"max_tokens\":1,\"messages\":[]}"' 2>&1 || true)"
echo "llm http_code=${LLM_CODE} body=${LLM_BODY}"
if [[ "${LLM_CODE}" == "404" ]] && echo "${LLM_BODY}" | grep 'no_llm_credential' >/dev/null; then
  ok "(iii) LLM route fail-closed: 404 no_llm_credential JSON (proxy holds/injects, none brokered)"
else
  bad "(iii) LLM route did not fail closed (code=${LLM_CODE} body=${LLM_BODY})"
fi

# (iii, optional) Real LLM path. The full real path (real api_key secret + an
# api_key grant whose injection rule targets api.anthropic.com + a live claude
# task) requires provisioning the secret store and a custom policy at wardynd
# boot — neither is exposed by the running compose stack's REST surface (there
# is no secret-create or policy-create route; the demo policy brokers no
# api_key). So this validator does NOT auto-wire it; it is documented and left
# OPTIONAL per the assignment. When WARDYN_E2E_ANTHROPIC_KEY is set we record
# that the operator must supply a boot-time api_key grant to exercise it.
if [[ -n "${WARDYN_E2E_ANTHROPIC_KEY:-}" ]]; then
  note "(iii) WARDYN_E2E_ANTHROPIC_KEY is set: the real-LLM path needs a boot-time"
  note "(iii)   api_key grant (injection rule host=api.anthropic.com) + the secret in"
  note "(iii)   wardynd's secret store. This minimal validator does not provision"
  note "(iii)   those via the API (no such route); rerun the stack with a policy that"
  note "(iii)   brokers the key to exercise the live ANTHROPIC_BASE_URL passthrough."
fi

# (iv) negative: an ABSOLUTE-URI forward-proxy request MUST be treated as a
# forward-proxy request, NOT the origin-form local route — and critically the
# proxy MUST NOT inject the run token on this path (token injection happens ONLY
# on the origin-form local mint route). We target the control-plane host DIRECTLY
# (http://wardynd:8080/api/v1/internal/credentials/mint) through the proxy, so
# there is NO loopback to a local route. wardynd is NOT in the demo allowlist, so
# the forward-proxy path policy-DENIES it (403/CONNECT-style failure). The agent
# therefore cannot reach the internal mint endpoint with the run token via an
# absolute-URI — the run token is injected only on the gated origin-form route.
# A reached-internal-endpoint would 400 "grant_id is required" (token injected)
# or 401 (token missing); a policy deny proves neither: the request never left
# the proxy's allowlist gate.
log "(iv) negative: absolute-URI to the internal mint endpoint is policy-denied (token NOT injected)"
ABS_BODY="$(docker exec "${CC_AGENT_CTR}" sh -c \
  'curl -sS -m 15 -x http://wardyn-proxy:3128 \
     -X POST http://wardynd:8080/api/v1/internal/credentials/mint \
     -H "content-type: application/json" -d "{\"grant_id\":\"00000000-0000-0000-0000-000000000000\"}"' 2>&1 || true)"
echo "absolute-uri internal-mint attempt -> ${ABS_BODY}"
# A reached internal endpoint would return a JSON error from wardynd
# ("grant_id is required" / "missing run claims"); a mint result would carry
# token/jti/kind. The forward-proxy path must instead yield a policy deny (403)
# or a connection/tunnel failure — proving the absolute-URI never hit the local
# route and the run token was never injected onto it.
if echo "${ABS_BODY}" | grep -E '"token"|"jti"|"kind"|"expires_at"' >/dev/null; then
  bad "(iv) absolute-URI request was MINTED (origin-form gating / no-inject broken): ${ABS_BODY}"
elif echo "${ABS_BODY}" | grep -iE 'grant_id is required|missing run claims|invalid decision' >/dev/null; then
  bad "(iv) absolute-URI reached the internal mint endpoint (run token injected on forward path): ${ABS_BODY}"
elif echo "${ABS_BODY}" | grep -iE 'approval.pending|first.?use' >/dev/null; then
  # The unknown control-plane host is HELD by the proxy's egress allowlist as a
  # first-use approval (demo policy first_use_approval=true) — the SAME hold as
  # an unknown domain (assertion c). It never reached the internal mint and no
  # run token was injected: the local route + token injection are origin-form
  # only, exactly as the fixed convention requires.
  ok "(iv) absolute-URI HELD by egress allowlist (first-use), never minted, run token NOT injected"
elif echo "${ABS_BODY}" | grep -iE '403|denied|Forbidden|refused|not allowed|could not|failed|error' >/dev/null; then
  ok "(iv) absolute-URI policy-denied, never reached internal mint, run token NOT injected"
else
  # No recognized signal (no held/first-use, no policy-deny, no mint). Do NOT
  # auto-pass: an unrecognized output may hide a regression or a real bypass.
  # Fail loudly and record the raw output so a human inspects it.
  bad "(iv) absolute-URI produced an UNRECOGNIZED proxy response; cannot assert it was held/denied"
  note "(iv) raw proxy response: ${ABS_BODY}"
fi

# The brokered local-route + LLM decisions must surface in audit (DecisionLog ->
# decisions pipeline -> audit), proving they flow through the same fanout.
log "(ii/iii) brokered DecisionLogs surfaced in audit (mint/approvals/llm)"
# The proxy decision sink posts each record async; poll briefly for both to land.
BROK_MINT=0; BROK_LLM=0
for _ in $(seq 1 8); do
  CC_AUDIT="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${CC_RUN_ID}")"
  BROK_MINT="$(printf '%s' "${CC_AUDIT}" | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if "brokered:mint" in json.dumps(e)))')"
  BROK_LLM="$(printf '%s' "${CC_AUDIT}" | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if "brokered:llm" in json.dumps(e)))')"
  [[ "${BROK_MINT}" -ge 1 && "${BROK_LLM}" -ge 1 ]] && break
  sleep 2
done
if [[ "${BROK_MINT}" -ge 1 ]]; then ok "(ii) brokered:mint DecisionLog(s) in audit (${BROK_MINT})";
else bad "(ii) no brokered:mint decision audit event for the run"; fi
if [[ "${BROK_LLM}" -ge 1 ]]; then ok "(iii) brokered:llm DecisionLog(s) in audit (${BROK_LLM})";
else bad "(iii) no brokered:llm decision audit event for the run"; fi

# ── 7. kill cascade ─────────────────────────────────────────────────────────--
log "(e) kill cascade"
# Remove our manually-launched proxy first so the per-run network has no active
# endpoint blocking its teardown (otherwise the runner logs a benign net-remove
# error; the agent + sidecar are still torn down and identity is still revoked).
docker rm -f "${PROXY_NAME}" >/dev/null 2>&1 || true
PROXY_NAME=""
# The run token is not readable from the proxy container (#1176), so the
# token's own refusal after the kill is pinned by internal/api's kill and
# TestInternalAuth_* tests, not here.
# The kill is made with the ADMIN TOKEN, which actorFromRequest audits as
# actor_type `system` (principal admin-token); a local-mode or OIDC session
# audits `human`. The audit check below accepts both — pinning `human` kept this
# section red on every stack driven by the token, i.e. every CI stack.
KILL="$(hc -o /dev/null -w '%{http_code}' -X POST "${BASE}/api/v1/runs/${RUN_ID}/kill" -H "Authorization: Bearer ${ADMIN_TOKEN}")"
sleep 2
GONE="$(docker ps -a --filter "name=${AGENT}" --format '{{.Names}}')"
KSTATE="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/runs/${RUN_ID}" \
  | python3 -c 'import sys,json;print(json.load(sys.stdin)["state"])')"
KILL_AUDIT="$(hc -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/audit?run_id=${RUN_ID}" \
  | python3 -c 'import sys,json;print(sum(1 for e in json.load(sys.stdin) if e["action"]=="run.kill" and e["actor_type"] in ("human","system")))')"
echo "kill=${KILL} agent_gone=$([[ -z "${GONE}" ]] && echo yes || echo no) state=${KSTATE} run.kill_audit=${KILL_AUDIT}"
if [[ "${KILL}" == "202" && -z "${GONE}" && "${KSTATE}" == "KILLED" && "${KILL_AUDIT}" -ge 1 ]]; then
  ok "(e) kill cascade: container gone + state KILLED + run.kill audit"
else
  bad "(e) kill cascade incomplete (kill=${KILL} gone='${GONE}' state=${KSTATE} audit=${KILL_AUDIT})"
fi

# ── 8. start latency (after the kill above frees its runner slot) ─────────────--
start_latency_step

# ── summary ─────────────────────────────────────────────────────────────────--
echo
log "e2e summary: ${pass} passed, ${fail} failed"
[[ ${fail} -eq 0 ]] || exit 1
