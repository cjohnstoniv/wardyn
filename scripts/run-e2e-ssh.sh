#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Live SSH gateway e2e (C5): brings up a DEDICATED, uniquely-namespaced compose
# stack (never the operator's/another job's stack — see PROJECT below), enables
# WARDYN_SSH_LISTEN, launches one interactive claude-code sandbox (the built
# image that carries socat + openssh-sftp-server, see docs/SSH.md's "Image
# contract"), and proves against a REAL `ssh`/`sftp` client:
#
#   - exec exit-code propagation (both a nonzero and a zero exit)
#   - an sftp round-trip: put + get + byte-compare
#   - a `-L` forward against an in-sandbox loopback listener (socat, started
#     over a separate exec)
#   - the audit rows for each: ssh.exec / ssh.sftp.transfer / ssh.forward
#   - a saved ssh-<session> recording, discovered via the audit trail's
#     session.recording.write event and fetched via the recordings API
#   - a foreign-key denial: a SECOND principal's MEMBER-role key (registered
#     directly in this stack's own Postgres — the same operator mechanism
#     docs/SSH.md's "Reclaiming a squatted fingerprint" section uses, since
#     there is no second human/OIDC identity to log in as here) against the
#     first principal's run
#   - concurrency: an SFTP transfer while a second session execs, both on the
#     SAME run
#   - F1 admin override: a THIRD principal's key, registered with role='admin'
#     the same direct-Postgres way, reaches the first principal's (member-
#     owned) run — and the resulting ssh.authenticate success row carries
#     data.override=true (internal/api/sshgateway.go's sshVerifiedAuth)
#   - in-place promotion (#131): a `wardyn attach` client mints its own
#     ticket and holds the terminal over the WEB WebSocket, a second `ssh -tt`
#     joins and is admitted read-only (the notice on ITS stderr), the web
#     holder drops, and the ssh client is promoted on the SAME socket — the
#     session.promote audit row AND a keystroke from that ssh session
#     actually reaching the shell are both asserted, because the row alone
#     only proves the server announced a promotion, never that it granted one
#   - SSH tickets (WARDYN_SSH_TICKETS=1): a seeded person's api token, a run that
#     person owns, and the host CLI with no registered key — exec, forward, shell
#     and sync over a ticket, the doors that refuse a ticket of the wrong kind, and
#     the ssh.authenticate rows with auth=ticket
#
# NOTE (F1.2, the 0.6 SSH-override lane): the admin-override block below HAS
# now been exercised against a live stack — 15/15 checks green, both override
# assertions included, in the 0.6 verification sweep. It needs an image built
# from THIS tree: the first red run was a stale shared wardyn/wardynd:local
# that predated migration 0043, so the key registration failed on a missing
# ssh_public_keys.role column, not on anything this script does.
#
# GUARD: Docker-dependent, like the other live lanes. No-op unless
# WARDYN_TEST_DOCKER=1.
#
# Tears the stack down (compose down --volumes, scoped to PROJECT only) on
# every exit path, success or failure — never touches any other stack.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"
source "${ROOT}/scripts/lib/common.sh"
# shellcheck source=scripts/lib/walk-api.sh
source "${ROOT}/scripts/lib/walk-api.sh"
# shellcheck source=scripts/lib/runner-limits.sh
source "${ROOT}/scripts/lib/runner-limits.sh"

if [[ "${WARDYN_TEST_DOCKER:-}" != "1" ]]; then
  skip_lane "run-e2e-ssh: set WARDYN_TEST_DOCKER=1 to run the Docker-dependent SSH e2e (skipping)."
fi
wardyn_pick_docker_host

command -v docker >/dev/null 2>&1 || die "docker not found"
command -v ssh >/dev/null 2>&1 || die "ssh client not found"
command -v sftp >/dev/null 2>&1 || die "sftp client not found"
command -v jq >/dev/null 2>&1 || die "jq not found"

# ── dedicated stack identity — NEVER the operator's/another job's stack ──────
PROJECT="${WARDYN_NS:-wardyn-ssh-e2e-$$}"
COMPOSE_FILE="${ROOT}/deploy/compose/docker-compose.yaml"
# pick_stack_ports [TAKEN...] — the stack's published host ports: the caller's own, else picked, never
# one of TAKEN or one picked for another port here. Called again before the bring-up's one retry.
pick_stack_ports() {
  API_PORT="${WARDYN_UP_PORT:-$(pick_free_port "$@")}"
  PG_PORT="${WARDYN_PG_PORT:-$(pick_free_port "$@" "${API_PORT}")}"
  SSH_PORT="${WARDYN_SSH_PORT:-$(pick_free_port "$@" "${API_PORT}" "${PG_PORT}")}"
  UI_SANDBOX_PORT="${WARDYN_UI_SANDBOX_PORT:-$(pick_free_port "$@" "${API_PORT}" "${PG_PORT}" "${SSH_PORT}")}"
  # The registry sidecar publishes a host port too, and nothing overrode it: on
  # a shared daemon this stack collided with the operator's own `wardyn-registry`
  # on the 5010 default and `compose up` died with "port is already allocated"
  # before wardynd ever started (observed live). Namespaced like the other three
  # — the one gap docs/ENV.md's WARDYN_REGISTRY_PORT row explicitly warns about.
  REGISTRY_PORT="${WARDYN_REGISTRY_PORT:-$(pick_free_port "$@" "${API_PORT}" "${PG_PORT}" "${SSH_PORT}" "${UI_SANDBOX_PORT}")}"
  BASE="http://127.0.0.1:${API_PORT}"
}
pick_stack_ports

# Project-unique agent image tag/repo (NOT the shared wardyn/agent-*:local
# convention every other e2e script trusts): on a box where wardyn_pick_docker_host
# routes to a native dockerd shared with concurrent agents/jobs, that shared,
# mutable tag can be re-pointed by someone else's build between "docker image
# inspect" and the run actually launching (observed live while developing this
# script: the shared tag briefly resolved to a pre-SSH-gateway image with
# neither socat nor sftp-server, failing every sftp/-L check with a clean but
# confusing "executable file not found in $PATH"). A repository name nobody
# else has any reason to write to removes the collision entirely. It stays
# per-run rather than stable: a stable tag behind the inspect short-circuit
# below would silently reuse an image built from an older Dockerfile, the
# same stale-image failure this comment opens with; the layer cache keeps the
# rebuild cheap. wardynd and wardyn-proxy get the same treatment: reusing the
# shared :local tag meant this lane graded whatever another job last built
# (observed live: 12 checks passed against a pre-0043 binary, then the
# override assertions died on a missing `role` column). docker-compose.yaml
# takes WARDYN_WARDYND_IMAGE / WARDYN_PROXY_IMAGE overrides; both default to
# the :local names, so no other caller changes.
AGENT_IMAGE="${PROJECT}/agent-claude-code:pinned"
WARDYND_IMAGE="wardyn/wardynd:${PROJECT}"
PROXY_IMAGE="wardyn/wardyn-proxy:${PROJECT}"
EDITORS_IMAGE="wardyn/editors:${PROJECT}"
EDITORS_VOLUME="${PROJECT}-editors-cache"

compose() {
  COMPOSE_PROJECT_NAME="${PROJECT}" WARDYN_NS="${PROJECT}" \
    WARDYN_UP_PORT="${API_PORT}" WARDYN_PG_PORT="${PG_PORT}" WARDYN_SSH_PORT="${SSH_PORT}" \
    WARDYN_REGISTRY_PORT="${REGISTRY_PORT}" WARDYN_UI_SANDBOX_PORT="${UI_SANDBOX_PORT}" \
    WARDYN_WARDYND_IMAGE="${WARDYND_IMAGE}" WARDYN_PROXY_IMAGE="${PROXY_IMAGE}" \
    WARDYN_SSH_LISTEN=":2222" WARDYN_SSH_ADVERTISE="127.0.0.1:${SSH_PORT}" WARDYN_SSH_TICKETS=1 \
    WARDYN_AGENT_IMAGES="$(jq -nc --arg img "${AGENT_IMAGE}" '{"claude-code":$img}')" \
    docker compose -p "${PROJECT}" -f "${COMPOSE_FILE}" "$@"
}

ADMIN_TOKEN="demo-admin-token" # compose's own default (WARDYN_LOCAL_MODE left off)
TMPDIR="$(mktemp -d /tmp/wardyn-e2e-ssh.XXXXXX)"
FAILED=0
note() { printf '  %s %s\n' "$1" "$2"; }
pass() { note "[pass]" "$1"; }
fail() { note "[FAIL]" "$1"; FAILED=1; }

teardown() {
  [[ -n "${MASTER_PID:-}" ]] && kill "${MASTER_PID}" >/dev/null 2>&1 || true
  [[ -n "${FWD_PID:-}" ]] && kill "${FWD_PID}" >/dev/null 2>&1 || true
  [[ -n "${WEB_PID:-}" ]] && kill "${WEB_PID}" >/dev/null 2>&1 || true
  [[ -n "${SSH2_PID:-}" ]] && kill "${SSH2_PID}" >/dev/null 2>&1 || true
  [[ -n "${TFWD_PID:-}" ]] && kill "${TFWD_PID}" >/dev/null 2>&1 || true
  [[ -n "${TSSH_PID:-}" ]] && kill "${TSSH_PID}" >/dev/null 2>&1 || true
  exec 4>&- 4<&- 2>/dev/null || true
  exec 5>&- 5<&- 2>/dev/null || true
  # Kill the run FIRST (best-effort) so wardynd stops+removes the per-run
  # agent+proxy sidecar containers itself, THEN tear down the compose stack.
  # `compose down` alone only knows about compose-managed resources (postgres,
  # wardynd) -- the docker driver creates wardyn-agent-<id>/wardyn-proxy-<id>
  # dynamically, outside compose's bookkeeping, and killing wardynd out from
  # under a still-running sandbox orphans them (observed live: two prior runs
  # of this script both left their sandbox + proxy containers running after a
  # clean pass/fail exit, until this fix).
  if [[ -n "${RUN_ID:-}" ]]; then
    local -a run_containers
    mapfile -t run_containers < <(docker ps -aq --no-trunc --filter "label=wardyn.run-id=${RUN_ID}")
    log "owned run container IDs at teardown: ${run_containers[*]}"
    curl -sS -X POST "${BASE}/api/v1/runs/${RUN_ID}/kill" -H "Authorization: Bearer ${ADMIN_TOKEN}" >/dev/null 2>&1 || true
    sleep 3
    if [[ ${#run_containers[@]} -gt 0 ]]; then
      docker rm -f "${run_containers[@]}" >/dev/null 2>&1 || true
    fi
  fi
  # The ticket block's run is the seeded person's: killed with that person's own token.
  if [[ -n "${PERSON_RUN_ID:-}" ]]; then
    local -a person_containers
    mapfile -t person_containers < <(docker ps -aq --no-trunc --filter "label=wardyn.run-id=${PERSON_RUN_ID}")
    log "owned ticket-run container IDs at teardown: ${person_containers[*]}"
    curl -sS -X POST "${BASE}/api/v1/runs/${PERSON_RUN_ID}/kill" -H "Authorization: Bearer ${PERSON_TOKEN:-${ADMIN_TOKEN}}" >/dev/null 2>&1 || true
    sleep 3
    if [[ ${#person_containers[@]} -gt 0 ]]; then
      docker rm -f "${person_containers[@]}" >/dev/null 2>&1 || true
    fi
  fi
  log "owned compose container IDs at teardown: $(compose ps -aq | tr '\n' ' ')"
  log "tearing down ${PROJECT} (compose down --volumes; this project only)"
  compose down --volumes >/dev/null 2>&1 || true
  # All three are this run's own per-project tags -- named by variable, never
  # a pattern sweep. Removing a tag leaves the build cache, so reruns stay cheap.
  docker rmi -f "${AGENT_IMAGE}" "${WARDYND_IMAGE}" "${PROXY_IMAGE}" "${EDITORS_IMAGE}" >/dev/null 2>&1 || true
  docker volume rm -f "${EDITORS_VOLUME}" >/dev/null 2>&1 || true
  rm -rf "${TMPDIR}"
}
# An explicit namespace may name an earlier invocation. Never adopt or clean it.
existing="$(docker ps -aq --filter "label=com.docker.compose.project=${PROJECT}")" || die "inspect container ownership failed"
[[ -z "${existing}" ]] || die "${PROJECT} already owns containers; choose a fresh WARDYN_NS"
for kind in network volume; do
  existing="$(docker "${kind}" ls -q --filter "label=com.docker.compose.project=${PROJECT}")" || die "inspect ${kind} ownership failed"
  [[ -z "${existing}" ]] || die "${PROJECT} already owns ${kind} resources; choose a fresh WARDYN_NS"
done
trap teardown EXIT

# ── build what we need ────────────────────────────────────────────────────────
# wardynd/wardyn-proxy: always built, to this project's OWN tags — never the
# shared, mutable wardyn/*:local, which on a shared daemon holds whatever
# another job last built. The layer cache makes the rebuild near-free.
compose build wardynd >/dev/null || die "build ${WARDYND_IMAGE} failed"
compose --profile build-only build proxy-image >/dev/null || die "build ${PROXY_IMAGE} failed"
# agent-claude-code: build straight to AGENT_IMAGE's project-unique repo (see
# its definition above) instead of make agent-images-core's shared :local tag.
docker image inspect "${AGENT_IMAGE}" >/dev/null 2>&1 || \
  docker build -f deploy/images/claude-code/Dockerfile -t "${AGENT_IMAGE}" "${ROOT}"

# ── bring up the dedicated stack ─────────────────────────────────────────────
# A picked port is free until Docker publishes it, so another process can take it first and `compose up`
# fails; retry once on new ports, as run-ui-e2e.sh does for its backend.
log "bringing up ${PROJECT} (api :${API_PORT}, pg :${PG_PORT}, ssh :${SSH_PORT})"
if ! compose up -d postgres wardynd; then
  log "compose up failed for ${PROJECT}; retrying once on new ports"
  compose down --volumes >/dev/null 2>&1 || true
  pick_stack_ports "${API_PORT}" "${PG_PORT}" "${SSH_PORT}" "${UI_SANDBOX_PORT}" "${REGISTRY_PORT}"
  log "bringing up ${PROJECT} (api :${API_PORT}, pg :${PG_PORT}, ssh :${SSH_PORT})"
  compose up -d postgres wardynd || die "compose up failed for ${PROJECT} (twice)"
fi
log "created compose container IDs: $(compose ps -aq | tr '\n' ' ')"
wait_healthy "${BASE}" 60 2 || { compose logs wardynd | tail -80; die "wardynd did not become healthy"; }
# Retry a few times (own curl, own connection each attempt) rather than trusting
# wait_healthy's last successful probe to still hold for the very next request.
SSH_ENABLED="false"
HEALTHZ_RAW=""
for _ in $(seq 1 10); do
  HEALTHZ_RAW="$(curl -sS "${BASE}/healthz" 2>&1)"
  SSH_ENABLED="$(printf '%s' "${HEALTHZ_RAW}" | jq -r '.ssh.enabled // false' 2>/dev/null || echo false)"
  [[ "${SSH_ENABLED}" == "true" ]] && break
  sleep 1
done
if [[ "${SSH_ENABLED}" != "true" ]]; then
  compose logs wardynd | tail -80
  die "ssh gateway not enabled per /healthz (WARDYN_SSH_LISTEN wiring broken, OR ${WARDYND_IMAGE} was built from a tree without it) -- last /healthz body: ${HEALTHZ_RAW}"
fi
pass "stack up, healthy, ssh gateway enabled (${BASE}, /healthz reports ssh.enabled=true)"
# The stack's Docker runner takes no run until it has limits (scripts/lib/runner-limits.sh); this
# walk declares its own, sized for its few runs.
# shellcheck disable=SC2317 # called by wardyn_ensure_runner_limits
wardyn() { compose exec -T -e WARDYN_URL=http://localhost:8080 wardynd /usr/local/bin/wardyn "$@"; }
WARDYN_SETUP_RUNNER_LIMITS="${WARDYN_SETUP_RUNNER_LIMITS:---max-runs 4 --total-cpu 8 --total-memory 16 --total-disk 80 --per-run-cpu 2 --per-run-memory 4 --per-run-disk 20}" \
  wardyn_ensure_runner_limits </dev/null || die "could not give the ssh walk's runner its limits"

# ── api helper ────────────────────────────────────────────────────────────────
# api METHOD PATH [JSON-BODY] -- writes the response body to $TMPDIR/resp.json,
# prints the HTTP status code on stdout.
api() { walk_api "${BASE}" "${ADMIN_TOKEN}" "${TMPDIR}/resp.json" "" "$@"; }

# ── 1. register the e2e principal's SSH key via the API ─────────────────────
ssh-keygen -t ed25519 -N "" -q -f "${TMPDIR}/owner_key" -C "wardyn-e2e-owner"
OWNER_PUB="$(cat "${TMPDIR}/owner_key.pub")"
status=$(api POST /api/v1/me/ssh-keys "$(jq -n --arg pk "${OWNER_PUB}" '{name:"e2e-owner",public_key:$pk}')")
if [[ "${status}" == "201" ]]; then
  pass "registered the e2e principal's SSH key via POST /api/v1/me/ssh-keys (201)"
else
  fail "register ssh key: status ${status}: $(cat "${TMPDIR}/resp.json")"
fi

# ── 2. launch one interactive claude-code sandbox (idle: agent-run never
#    execs, so no model credential is needed — see docs/SSH.md + the
#    interactive-repl task's own task.yaml for this exact, already-proven
#    convention) ────────────────────────────────────────────────────────────
RUN_BODY='{"agent":"claude-code","repo":"local:e2e","confinement_class":"CC1","interactive":true,
  "inline_policy":{"allowed_domains":[],"first_use_approval":"always_deny",
  "min_confinement_class":"CC1","auto_stop_after_sec":-1}}'
status=$(api POST /api/v1/runs "${RUN_BODY}")
if [[ "${status}" != "201" && "${status}" != "200" ]]; then
  cat "${TMPDIR}/resp.json"
  die "create run: status ${status}"
fi
RUN_ID="$(jq -r '.id' "${TMPDIR}/resp.json")"
[[ -n "${RUN_ID}" && "${RUN_ID}" != "null" ]] || die "create run: no id in response: $(cat "${TMPDIR}/resp.json")"
log "run ${RUN_ID} created, waiting for RUNNING"

state=""
for _ in $(seq 1 60); do
  status=$(api GET "/api/v1/runs/${RUN_ID}")
  [[ "${status}" == "200" ]] || { sleep 2; continue; }
  state="$(jq -r '.state' "${TMPDIR}/resp.json")"
  [[ "${state}" == "RUNNING" ]] && break
  [[ "${state}" =~ ^(FAILED|KILLED|STOPPED)$ ]] && { cat "${TMPDIR}/resp.json"; die "run ${RUN_ID} reached terminal state ${state} instead of RUNNING"; }
  sleep 2
done
[[ "${state}" == "RUNNING" ]] || die "run ${RUN_ID} did not reach RUNNING in time (last state=${state})"
pass "run ${RUN_ID} is RUNNING"
log "created run container IDs: $(docker ps -aq --no-trunc --filter "label=wardyn.run-id=${RUN_ID}" | tr '\n' ' ')"

# ── editors mode (make test-e2e-ssh-editors): real editor clients, in a
#    container, against this run's gateway; replaces the checks below ─────────
if [[ "${WARDYN_E2E_SSH_EDITORS:-}" == "1" ]]; then
  docker build -q -t "${EDITORS_IMAGE}" "${ROOT}/test/editors" >/dev/null || die "build ${EDITORS_IMAGE} failed"
  # Host network: the gateway is published on the host's loopback.
  # Downloaded IDE archives land in a per-project volume, removed at teardown; an
  # absolute WARDYN_E2E_EDITORS_CACHE path keeps them across local reruns instead.
  EDITORS_CACHE="${WARDYN_E2E_EDITORS_CACHE:-${EDITORS_VOLUME}}"
  docker run --rm --network host -v "${TMPDIR}/owner_key:/keys/owner_key:ro" -v "${EDITORS_CACHE}:/cache" \
    -e GW_HOST=127.0.0.1 -e GW_PORT="${SSH_PORT}" -e GW_USER="${RUN_ID}" \
    "${EDITORS_IMAGE}" ${WARDYN_E2E_SSH_EDITOR_CLIENTS:-mutagen jetbrains} || fail "an editor client check failed"
  [[ "${FAILED}" -eq 0 ]] && log "SSH EDITORS: PASS" || printf '\033[1;31m[error]\033[0m SSH EDITORS: FAIL\n' >&2
  exit "${FAILED}"
fi

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=8)

# open_forward PORT_VAR PID_VAR SOCKET LOG — an ssh master (control socket SOCKET) holding a -L forward
# from a picked local port on 127.0.0.1 to the sandbox's 127.0.0.1:9191; sets PORT_VAR and PID_VAR. ssh
# cannot choose the local port itself, and a picked one is free until ssh binds it. The forward names
# 127.0.0.1: with no address ssh listens on 127.0.0.1 and ::1 and takes either one as the forward, so a
# port another process held on 127.0.0.1 alone left ssh serving ::1 while the probes reached that
# process. With the one address and ExitOnForwardFailure a lost race makes ssh exit, and ssh opens its
# control socket only after it has set up the forward, so `-O check` answering means ssh holds the
# port. A master that exits first is started again on another port, up to three starts. PID_VAR is the
# running master from its start (teardown stops it) and is empty when no start came up.
open_forward() {
  local port_var="$1" pid_var="$2" sock="$3" log="$4" port pid taken="" try
  for try in 1 2 3; do
    # shellcheck disable=SC2086 # one word per port
    port="$(pick_free_port ${taken})"
    ssh -M -N -S "${sock}" -o ExitOnForwardFailure=yes -L "127.0.0.1:${port}:127.0.0.1:9191" \
      "${SSH_OPTS[@]}" -i "${TMPDIR}/owner_key" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" >"${log}" 2>&1 &
    pid=$!
    printf -v "${pid_var}" '%s' "${pid}"
    for _ in $(seq 1 100); do
      if ssh -S "${sock}" -O check -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" >/dev/null 2>&1; then
        printf -v "${port_var}" '%s' "${port}"
        return 0
      fi
      kill -0 "${pid}" 2>/dev/null || break
      sleep 0.1
    done
    kill "${pid}" >/dev/null 2>&1 || true
    wait "${pid}" 2>/dev/null || true
    printf -v "${pid_var}" ''
    log "ssh -L on local port ${port} did not come up (start ${try} of 3): $(tr '\n' ' ' <"${log}")"
    taken+=" ${port}"
  done
  return 1
}
ssh_run() { ssh "${SSH_OPTS[@]}" -i "${TMPDIR}/owner_key" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" "$@"; }

# ── 3. exec exit-code propagation ────────────────────────────────────────────
if out=$(ssh_run "echo wardyn-exec-ok"); [[ $? -eq 0 && "${out}" == *"wardyn-exec-ok"* ]]; then
  pass "exec: zero-exit command propagates exit 0 and stdout"
else
  fail "exec zero-exit: rc=$? out=${out}"
fi
ssh_run "exit 37"
rc=$?
if [[ "${rc}" -eq 37 ]]; then
  pass "exec: nonzero exit code (37) propagated exactly"
else
  fail "exec exit-code propagation: got rc=${rc}, want 37"
fi

# ── 4. sftp round-trip: put + get + byte-compare ─────────────────────────────
head -c 65536 /dev/urandom > "${TMPDIR}/sftp_src.bin"
sftp -b - "${SSH_OPTS[@]}" -i "${TMPDIR}/owner_key" -P "${SSH_PORT}" "${RUN_ID}@127.0.0.1" >"${TMPDIR}/sftp.log" 2>&1 <<SFTP
put ${TMPDIR}/sftp_src.bin /home/agent/e2e-sftp.bin
get /home/agent/e2e-sftp.bin ${TMPDIR}/sftp_dst.bin
SFTP
if [[ $? -eq 0 ]] && cmp -s "${TMPDIR}/sftp_src.bin" "${TMPDIR}/sftp_dst.bin"; then
  pass "sftp round-trip: put + get, byte-identical (64 KiB)"
else
  fail "sftp round-trip: $(cat "${TMPDIR}/sftp.log")"
fi

# ── 5. -L forward against an in-sandbox loopback listener ───────────────────
# Start an in-sandbox echo listener (socat, the SAME binary the gateway itself
# execs for a real -L forward) detached from this exec's own stdout/stderr so
# the launching `sh -c` returns immediately instead of blocking on a still-open
# pipe (see internal/api/sshgateway_channels.go's ExecStream contract).
ssh_run "nohup socat TCP-LISTEN:9191,reuseaddr,fork EXEC:'/bin/cat' >/tmp/e2e-socat.log 2>&1 </dev/null & sleep 1; echo listener-started"
fwd_up=0
open_forward FWD_LOCAL_PORT FWD_PID "${TMPDIR}/forward.sock" "${TMPDIR}/forward.log" && fwd_up=1
if [[ "${fwd_up}" -eq 1 ]]; then
  exec 9<>"/dev/tcp/127.0.0.1/${FWD_LOCAL_PORT}"
  printf 'wardyn-forward-probe\n' >&9
  reply=""
  read -r -t 5 reply <&9 || true
  exec 9>&- 9<&-
  # Closing fd 9 above ends ONLY this direct-tcpip channel -- the ssh -N -L
  # session itself stays up (it can serve another forwarded connection), so
  # handleSSHConn's per-connection context is untouched and the server-side
  # goroutine finishes its own recordAudit write cleanly. Give that a moment
  # BEFORE killing the whole session below: killing the session tears down
  # handleSSHConn's connCtx, and if that happens while the (already-ending)
  # channel goroutine is still mid-cleanup, the two race and the audit write
  # can lose (observed live: a same-instant kill silently dropped the
  # ssh.forward row even though the forward itself demonstrably worked).
  sleep 2
  if [[ "${reply}" == "wardyn-forward-probe" ]]; then
    pass "-L forward: byte round-trip through the sandbox's own loopback (socat echo)"
  else
    fail "-L forward: probe echoed back '${reply}', want 'wardyn-forward-probe'"
  fi
else
  fail "-L forward: local forwarded port never became reachable"
fi
kill "${FWD_PID}" >/dev/null 2>&1 || true
wait "${FWD_PID}" 2>/dev/null || true
FWD_PID=""

# ── 6. a saved ssh-<session> recording, via the audit trail + recordings API ─
# -tt forces a pty-req (real Cols/Rows) even though stdin is piped, not a real
# terminal -- bridgeSSHShell's Attach needs a real size for tmux to render into.
# The leading sleep gives the pty/tmux attach time to finish establishing
# before the first keystroke arrives; the trailing `exit` ends the session
# deliberately rather than relying on stdin EOF against a persistent tmux
# session (which does not necessarily close the channel — see docs/SSH.md).
(sleep 2; printf 'echo wardyn-recording-marker\n'; sleep 2; printf 'exit\n') \
  | timeout 15 ssh -tt "${SSH_OPTS[@]}" -i "${TMPDIR}/owner_key" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" >"${TMPDIR}/shell.log" 2>&1 || true
REC_KEY=""
for _ in $(seq 1 10); do
  status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
  REC_KEY="$(jq -r '[.[] | select(.action=="session.recording.write")][0].data.key // empty' "${TMPDIR}/resp.json" 2>/dev/null)"
  [[ -n "${REC_KEY}" ]] && break
  sleep 1
done
if [[ -n "${REC_KEY}" ]]; then
  status=$(api GET "/api/v1/runs/${RUN_ID}/recording/${REC_KEY}")
  if [[ "${status}" == "200" ]] && grep -q "wardyn-recording-marker" "${TMPDIR}/resp.json"; then
    pass "ssh-<session> recording saved (key=${REC_KEY}) and fetchable via the recordings API, contains the session's own output"
  else
    fail "recording fetch: status ${status} for key ${REC_KEY}"
  fi
else
  fail "no session.recording.write audit event appeared for the ssh shell session (log: $(cat "${TMPDIR}/shell.log"))"
fi

# ── 7. audit rows for ssh.exec / ssh.sftp.transfer / ssh.forward ─────────────────────
for action in ssh.exec ssh.sftp.transfer ssh.forward; do
  count=0
  for _ in $(seq 1 5); do
    status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
    count="$(jq --arg a "${action}" '[.[] | select(.action==$a and .outcome=="success")] | length' "${TMPDIR}/resp.json")"
    [[ "${count}" -ge 1 ]] && break
    sleep 1
  done
  if [[ "${count}" -ge 1 ]]; then
    pass "audit: ${count} successful ${action} row(s)"
  else
    fail "audit: no successful ${action} row found"
  fi
done
status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
exec37_count="$(jq '[.[] | select(.action=="ssh.exec" and .outcome=="success" and (.data.exit==37))] | length' "${TMPDIR}/resp.json")"
if [[ "${exec37_count}" -ge 1 ]]; then
  pass "audit: ssh.exec row records the exact exit code (37) exec propagated above"
else
  fail "audit: no ssh.exec row recorded exit=37"
fi

# ── 8. concurrency: an SFTP transfer while a second session execs ───────────
head -c 33554432 /dev/urandom > "${TMPDIR}/concurrent_src.bin" # 32 MiB, so the transfer overlaps the exec
(
  sftp -b - "${SSH_OPTS[@]}" -i "${TMPDIR}/owner_key" -P "${SSH_PORT}" "${RUN_ID}@127.0.0.1" >"${TMPDIR}/concurrent_sftp.log" 2>&1 <<SFTP
put ${TMPDIR}/concurrent_src.bin /home/agent/e2e-concurrent.bin
SFTP
  echo $? > "${TMPDIR}/concurrent_sftp.rc"
) &
SFTP_BG_PID=$!
concurrent_out=$(ssh_run "echo wardyn-concurrent-exec-ok")
concurrent_rc=$?
wait "${SFTP_BG_PID}"
sftp_rc="$(cat "${TMPDIR}/concurrent_sftp.rc" 2>/dev/null || echo 1)"
if [[ "${concurrent_rc}" -eq 0 && "${concurrent_out}" == *"wardyn-concurrent-exec-ok"* && "${sftp_rc}" -eq 0 ]]; then
  pass "concurrency: exec completed correctly WHILE a 32 MiB sftp put was in flight on the same run"
else
  fail "concurrency: exec_rc=${concurrent_rc} out=${concurrent_out} sftp_rc=${sftp_rc} ($(cat "${TMPDIR}/concurrent_sftp.log" 2>/dev/null))"
fi

# ── 9. foreign-key denial: a second principal's MEMBER key on someone else's
#    run (F1: owner-OR-admin authorization, and this key is neither) ────────
# No second human/OIDC identity exists in this stack to log in as, so the
# second principal's key is registered the same way an operator would per
# docs/SSH.md's "Reclaiming a squatted fingerprint" — directly in this
# project's OWN Postgres, with the 0043 role column left at its DEFAULT
# ('member' — see the migration's own doc on why 'admin' is never a safe
# default). run.CreatedBy is the admin-bearer principal ("admin-token",
# internal/api/runs_policy.go's adminTokenPrincipal) that created RUN_ID
# above; this key is registered under a DIFFERENT, non-admin principal, so
# sshAuth's owner-OR-admin check (run.CreatedBy == key.Principal, OR
# key.Role == oidc.RoleAdmin) must refuse it on BOTH arms.
ssh-keygen -t ed25519 -N "" -q -f "${TMPDIR}/foreign_key" -C "wardyn-e2e-foreign"
FOREIGN_FP="$(ssh-keygen -lf "${TMPDIR}/foreign_key.pub" | awk '{print $2}')"
FOREIGN_PUB="$(cat "${TMPDIR}/foreign_key.pub")"
# Direct single-quoted interpolation (not psql's -v/:'var' substitution, which
# needs `docker compose exec`'s own arg parsing to leave ":'name'" untouched
# and did not) -- safe here because both values are ssh-keygen's OWN output:
# a "SHA256:<base64>" fingerprint and an "ssh-ed25519 <base64> <comment>"
# authorized_keys line, neither of which can ever contain a single quote.
INSERT_SQL="INSERT INTO ssh_public_keys (fingerprint, principal, name, public_key, created_at) VALUES ('${FOREIGN_FP}', 'e2e-foreign-principal', 'foreign-e2e-key', '${FOREIGN_PUB}', now());"
compose exec -T postgres psql -U wardyn -d wardyn -v ON_ERROR_STOP=1 -c "${INSERT_SQL}" \
  >"${TMPDIR}/foreign_insert.log" 2>&1
if [[ $? -ne 0 ]]; then
  fail "foreign-key setup: could not insert the second principal's key: $(cat "${TMPDIR}/foreign_insert.log")"
else
  denial_out=$(ssh "${SSH_OPTS[@]}" -i "${TMPDIR}/foreign_key" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" "echo should-never-run" 2>&1)
  denial_rc=$?
  status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
  denied_row="$(jq --arg fp "${FOREIGN_FP}" \
    '[.[] | select(.action=="ssh.authenticate" and .outcome=="failure" and .target==$fp and .data.reason=="not the run owner")] | length' \
    "${TMPDIR}/resp.json")"
  if [[ "${denial_rc}" -ne 0 && "${denial_out}" != *"should-never-run"* && "${denied_row}" -ge 1 ]]; then
    pass "member-key denial: non-owner, non-admin key refused (rc=${denial_rc}) and audited ssh.authenticate failure reason=\"not the run owner\""
  else
    fail "member-key denial: rc=${denial_rc} out=${denial_out} audited_denial_rows=${denied_row}"
  fi
fi

# ── 10. F1 admin override: an ADMIN-role key reaches a run it does not own,
#    audited with data.override=true ──────────────────────────────────────
# THIRD principal, registered the same direct-Postgres way as step 9's foreign
# key, but this time with role='admin' explicitly (the column 0043 adds —
# internal/db/migrations/0043_ssh_key_role.sql). RUN_ID is owned by
# "admin-token" (see step 9's comment), a DIFFERENT principal than this key's
# — so success here can only come from sshAuth's admin arm
# (run.CreatedBy != rec.Principal but rec.Role == oidc.RoleAdmin,
# internal/api/sshgateway.go), never the owner arm.
ssh-keygen -t ed25519 -N "" -q -f "${TMPDIR}/admin_key" -C "wardyn-e2e-admin"
ADMIN_KEY_FP="$(ssh-keygen -lf "${TMPDIR}/admin_key.pub" | awk '{print $2}')"
ADMIN_KEY_PUB="$(cat "${TMPDIR}/admin_key.pub")"
# Same single-quoted-interpolation safety note as step 9's INSERT_SQL: both
# values are ssh-keygen's own output and cannot contain a single quote.
# role_checked_at = now(): the 0046 bounded-stale gate refuses an admin
# override whose stamp is NULL (a never-checked key) or older than
# WARDYN_SSH_ROLE_TTL — a direct-SQL registration must stamp it, exactly as
# docs/SSH.md's operator-mechanism note says. (First live run of this arm
# caught the omission: rc=255, reason "admin override stale".)
ADMIN_INSERT_SQL="INSERT INTO ssh_public_keys (fingerprint, principal, name, public_key, role, role_checked_at, created_at) VALUES ('${ADMIN_KEY_FP}', 'e2e-admin-principal', 'admin-e2e-key', '${ADMIN_KEY_PUB}', 'admin', now(), now());"
compose exec -T postgres psql -U wardyn -d wardyn -v ON_ERROR_STOP=1 -c "${ADMIN_INSERT_SQL}" \
  >"${TMPDIR}/admin_insert.log" 2>&1
if [[ $? -ne 0 ]]; then
  fail "admin-override setup: could not insert the admin-role key: $(cat "${TMPDIR}/admin_insert.log")"
else
  override_out=$(ssh "${SSH_OPTS[@]}" -i "${TMPDIR}/admin_key" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" "echo wardyn-override-ok" 2>&1)
  override_rc=$?
  status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
  override_row="$(jq --arg fp "${ADMIN_KEY_FP}" \
    '[.[] | select(.action=="ssh.authenticate" and .outcome=="success" and .target==$fp and .data.override==true)] | length' \
    "${TMPDIR}/resp.json")"
  if [[ "${override_rc}" -eq 0 && "${override_out}" == *"wardyn-override-ok"* && "${override_row}" -ge 1 ]]; then
    pass "admin override: admin-role key reached a run it does not own, and ssh.authenticate success is audited with data.override=true"
  else
    fail "admin override: rc=${override_rc} out=${override_out} audited_override_rows=${override_row}"
  fi
fi

# ── 11. in-place promotion (#131): web holds, ssh observes read-only, web
#    drops, ssh is promoted on its own socket ─────────────────────────────
# `wardyn attach` is the exact client the console's terminal uses: it mints
# its own single-use ticket (POST /runs/{id}/attach/ticket) and dials the WS
# attach endpoint with it — built once here, the same way run-e2e-live.sh
# already builds the CLI on this host.
go build -o "${TMPDIR}/wardyn" ./cmd/wardyn || die "build wardyn CLI failed"

# Hold the web terminal. Its stdin is one end of a FIFO this script keeps
# open at fd 5 (read+write, so it never sees EOF) -- the client sends no
# keystrokes; it only occupies the writer slot until killed below.
mkfifo "${TMPDIR}/web_stdin"
exec 5<>"${TMPDIR}/web_stdin"
WARDYN_URL="${BASE}" WARDYN_ADMIN_TOKEN="${ADMIN_TOKEN}" "${TMPDIR}/wardyn" attach "${RUN_ID}" \
  <"${TMPDIR}/web_stdin" >"${TMPDIR}/web_attach.log" 2>&1 &
WEB_PID=$!

held=0
for _ in $(seq 1 15); do
  status=$(api GET "/api/v1/runs/${RUN_ID}/attach/holder")
  src="$(jq -r '.source // empty' "${TMPDIR}/resp.json" 2>/dev/null)"
  [[ "${src}" == "web" ]] && { held=1; break; }
  sleep 1
done
if [[ "${held}" -eq 1 ]]; then
  pass "promotion: web attach holds the terminal (GET attach/holder source=web)"
else
  fail "promotion: web attach never registered as the writer (log: $(cat "${TMPDIR}/web_attach.log"))"
fi

# A second session, an ssh -tt observer, on its own FIFO (fd 4) so it can be
# driven in two acts: read the read-only notice now, then send a real
# keystroke once promoted, later.
mkfifo "${TMPDIR}/ssh2_in"
exec 4<>"${TMPDIR}/ssh2_in"
timeout 90 ssh -tt "${SSH_OPTS[@]}" -i "${TMPDIR}/owner_key" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" \
  <"${TMPDIR}/ssh2_in" >"${TMPDIR}/ssh2_out.log" 2>"${TMPDIR}/ssh2_err.log" &
SSH2_PID=$!

readonly_seen=0
for _ in $(seq 1 15); do
  grep -q "wardyn: read-only" "${TMPDIR}/ssh2_err.log" 2>/dev/null && { readonly_seen=1; break; }
  sleep 1
done
if [[ "${readonly_seen}" -eq 1 ]]; then
  pass "promotion: ssh observer admitted read-only, notice on stderr ($(grep 'wardyn: read-only' "${TMPDIR}/ssh2_err.log"))"
else
  fail "promotion: ssh observer never saw the read-only notice on stderr (log: $(cat "${TMPDIR}/ssh2_err.log"))"
fi

# Drop the web holder. `wardyn attach` wires SIGTERM to a clean detach
# (cmd/wardyn/attach.go's runAttach / signal.NotifyContext).
kill "${WEB_PID}" >/dev/null 2>&1 || true
wait "${WEB_PID}" 2>/dev/null || true
WEB_PID=""

promoted_notice=0
for _ in $(seq 1 15); do
  grep -q "wardyn: you now hold this terminal" "${TMPDIR}/ssh2_err.log" 2>/dev/null && { promoted_notice=1; break; }
  sleep 1
done
if [[ "${promoted_notice}" -eq 1 ]]; then
  pass "promotion: ssh observer's stderr carries the promotion notice after the web holder dropped"
else
  fail "promotion: no promotion notice on the ssh observer's stderr after the web holder dropped (log: $(cat "${TMPDIR}/ssh2_err.log"))"
fi

promote_row=0
for _ in $(seq 1 10); do
  status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
  promote_row="$(jq '[.[] | select(.action=="session.promote" and .outcome=="success" and .data.source=="ssh")] | length' "${TMPDIR}/resp.json")"
  [[ "${promote_row}" -ge 1 ]] && break
  sleep 1
done
if [[ "${promote_row}" -ge 1 ]]; then
  pass "audit: session.promote row recorded for the ssh observer (${promote_row})"
else
  fail "audit: no session.promote row for the ssh observer"
fi

# The assertion that matters: a keystroke from the NOW-promoted ssh session
# reaches the shell. The audit row above only proves the server announced a
# promotion; only the shell's own echo of this command proves it granted one.
printf 'echo wardyn-promoted-keystroke-marker\n' >&4
keystroke_seen=0
for _ in $(seq 1 15); do
  grep -q "wardyn-promoted-keystroke-marker" "${TMPDIR}/ssh2_out.log" 2>/dev/null && { keystroke_seen=1; break; }
  sleep 1
done
if [[ "${keystroke_seen}" -eq 1 ]]; then
  pass "promotion: a keystroke from the promoted ssh session reached the shell (its own echo came back)"
else
  fail "promotion: keystroke from the promoted ssh session never reached the shell (out: $(cat "${TMPDIR}/ssh2_out.log"))"
fi

printf 'exit\n' >&4
wait "${SSH2_PID}" 2>/dev/null || true
SSH2_PID=""
exec 4>&- 4<&-
exec 5>&- 5<&-

# A multiplexed transport must survive key removal while both kinds of NEW
# channel fail. ProxyCommand=false forbids ssh from hiding failure by reconnecting.
CONTROL_SOCKET="${TMPDIR}/offboarding.sock"
open_forward REVOKE_FORWARD_PORT MASTER_PID "${CONTROL_SOCKET}" "${TMPDIR}/offboarding-master.log" \
  || die "offboarding SSH transport did not start"
multiplex_ssh() {
  ssh -S "${CONTROL_SOCKET}" -o ProxyCommand=false "${SSH_OPTS[@]}" -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" "$@"
}
if out=$(multiplex_ssh "echo wardyn-before-revoke"); [[ $? == 0 && "${out}" == *wardyn-before-revoke* ]]; then
  pass "offboarding: session channel works on the original transport"
else
  fail "offboarding: session positive control failed"
fi
exec 9<>"/dev/tcp/127.0.0.1/${REVOKE_FORWARD_PORT}"
printf 'wardyn-before-revoke\n' >&9
reply=""
read -r -t 5 reply <&9 || true
exec 9>&- 9<&-
[[ "${reply}" == "wardyn-before-revoke" ]] || fail "offboarding: forwarding positive control failed"
status=$(api DELETE /api/v1/people/admin-token/ssh-keys)
if [[ "${status}" == 200 ]] && jq -e '.count == 1' "${TMPDIR}/resp.json" >/dev/null; then
  pass "offboarding: admin removal deletes the principal's registered key"
else
  fail "offboarding: admin removal status=${status} body=$(cat "${TMPDIR}/resp.json")"
fi
if multiplex_ssh "echo should-never-run" >"${TMPDIR}/offboarding-session.log" 2>&1; then
  fail "offboarding: revoked key opened another session"
fi
exec 9<>"/dev/tcp/127.0.0.1/${REVOKE_FORWARD_PORT}"
printf 'wardyn-after-revoke\n' >&9
reply=""
read -r -t 5 reply <&9 || true
exec 9>&- 9<&-
[[ "${reply}" != "wardyn-after-revoke" ]] || fail "offboarding: revoked key opened another forward"
status=$(api GET "/api/v1/audit?run_id=${RUN_ID}")
if [[ "${status}" == 200 ]] && jq -e '
  [.[] | select(.action == "ssh.channel.reject" and .outcome == "failure") | .data.channel_type] |
  (index("session") != null and index("direct-tcpip") != null)
' "${TMPDIR}/resp.json" >/dev/null && \
  ssh -S "${CONTROL_SOCKET}" -O check -p "${SSH_PORT}" "${RUN_ID}@127.0.0.1" >/dev/null 2>&1; then
  pass "offboarding: revoked key cannot open session or forwarding channels on its still-connected transport"
else
  fail "offboarding: missing per-channel refusals or original transport disappeared"
fi
kill "${MASTER_PID}" >/dev/null 2>&1 || true
wait "${MASTER_PID}" 2>/dev/null || true
MASTER_PID=""

# ── 12. SSH tickets (WARDYN_SSH_TICKETS=1): a person with no registered key ───
# The stack has one admin bearer and no signed-in person, and SSH tickets are minted for a person only, so one
# person is seeded as run-e2e-ui-sandbox.sh seeds its people: a wdn_ api token, a row in this project's own
# Postgres hashed the way GetAPITokenByRaw reads it. The token is made here, lives in PERSON_TOKEN only and is
# never printed. The person launches their own run, and the host CLI built above runs as that person with
# WARDYN_ADMIN_TOKEN removed. The person registers no SSH key, so every connection below takes a ticket.
# The CLI pins the gateway's host key in ~/.wardyn/known_hosts and keeps sync state under ~/.local/state, as it
# does for anyone; ssh(1) reads that file from the passwd home, so HOME is left as it is.
TCLI="${TMPDIR}/wardyn"
PERSON_TOKEN=""
PERSON_RUN_ID=""
pwardyn() { WARDYN_URL="${BASE}" WARDYN_TOKEN="${PERSON_TOKEN}" timeout 90 env -u WARDYN_ADMIN_TOKEN "${TCLI}" "$@"; }
pssh() { WARDYN_URL="${BASE}" WARDYN_TOKEN="${PERSON_TOKEN}" timeout 90 env -u WARDYN_ADMIN_TOKEN ssh "$@"; }
papi() { walk_api "${BASE}" "${PERSON_TOKEN}" "${TMPDIR}/presp.json" 30 "$@"; }
seed_person_token() { # PRINCIPAL -> prints the raw token once its row is in
  local principal="$1" raw sha
  raw="wdn_$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
  sha="$(printf '%s' "${raw}" | sha256sum | cut -d' ' -f1)"
  compose exec -T postgres psql -U wardyn -d wardyn -v ON_ERROR_STOP=1 -c \
    "INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256, kind, expires_at)
     VALUES (gen_random_uuid(), '${principal}', '${principal}@e2e.wardyn.invalid', 'user', 'standard', '[]', false, 'e2e ${principal}', '${sha}', 'api', now() + interval '1 day');" \
    </dev/null >"${TMPDIR}/seed-person.log" 2>&1 || { echo "seed ${principal}: $(cat "${TMPDIR}/seed-person.log")" >&2; return 1; }
  printf '%s' "${raw}"
}
# mint_ticket [PURPOSE] -> prints the ticket the person's mint returns (a terminal ticket with no purpose); rc 1 if refused
mint_ticket() {
  local q=""
  [[ -n "${1:-}" ]] && q="?purpose=$1"
  [[ "$(papi POST "/api/v1/runs/${PERSON_RUN_ID}/attach/ticket${q}")" == "200" ]] || return 1
  jq -r '.ticket' "${TMPDIR}/presp.json"
}
# probe_port PORT MSG -> prints the line that comes back within 3 s from 127.0.0.1:PORT; nothing when the
# connection is refused or closed
probe_port() { ( exec 9<>"/dev/tcp/127.0.0.1/$1" && printf '%s\n' "$2" >&9 && read -r -t 3 line <&9 && printf '%s' "${line}" ) 2>/dev/null; }
# ticket_audit_rows JQ-FILTER -> prints how many of the person's run's audit rows the filter keeps
ticket_audit_rows() {
  api GET "/api/v1/audit?run_id=${PERSON_RUN_ID}" >/dev/null
  jq "[.[] | select(${1})] | length" "${TMPDIR}/resp.json"
}

# wait_ticket_audit JQ-FILTER -> prints how many of the person's run's audit rows the filter keeps, read for up to
# five seconds (rows land a moment after the connection) until there is one
wait_ticket_audit() {
  local n=0
  for _ in $(seq 1 5); do
    n="$(ticket_audit_rows "$1")"
    [[ "${n}" -ge 1 ]] && break
    sleep 1
  done
  printf '%s' "${n}"
}

ssh_tickets_block() {
  local out rc tk s1 s2 reply a_port b_port n p
  # Ports picked on this host never take the stack's own.
  local -a stack_ports=("${API_PORT}" "${PG_PORT}" "${SSH_PORT}" "${UI_SANDBOX_PORT}" "${REGISTRY_PORT}")
  PERSON_TOKEN="$(seed_person_token e2e-person)" || { fail "tickets: set-up: could not seed the person's api token"; return 1; }
  s1=$(curl -sS --max-time 30 -o "${TMPDIR}/me.json" -w '%{http_code}' "${BASE}/api/v1/me" -H "Authorization: Bearer ${PERSON_TOKEN}")
  if [[ "${s1}" == "200" && "$(jq -r '.principal' "${TMPDIR}/me.json")" == "e2e-person" ]]; then
    pass "tickets: set-up: the seeded api token signs in as e2e-person"
  else
    fail "tickets: set-up: the seeded token's /me: status ${s1}"
    return 1
  fi
  if [[ "$(curl -sS --max-time 30 "${BASE}/healthz" | jq -r '.ssh.tickets // false')" == "true" ]]; then
    pass "tickets: set-up: /healthz reports ssh.tickets=true"
  else
    fail "tickets: set-up: /healthz does not report ssh.tickets=true (WARDYN_SSH_TICKETS not reaching wardynd)"
    return 1
  fi
  s1=$(papi POST /api/v1/runs "${RUN_BODY}")
  PERSON_RUN_ID="$(jq -r '.id // empty' "${TMPDIR}/presp.json")"
  if [[ ( "${s1}" != "201" && "${s1}" != "200" ) || -z "${PERSON_RUN_ID}" ]]; then
    fail "tickets: set-up: the person's run was not created: status ${s1}: $(cat "${TMPDIR}/presp.json")"
    return 1
  fi
  s2=""
  for _ in $(seq 1 60); do
    [[ "$(papi GET "/api/v1/runs/${PERSON_RUN_ID}")" == "200" ]] && s2="$(jq -r '.state' "${TMPDIR}/presp.json")"
    [[ "${s2}" == "RUNNING" || "${s2}" =~ ^(FAILED|KILLED|STOPPED)$ ]] && break
    sleep 2
  done
  if [[ "${s2}" == "RUNNING" ]]; then
    pass "tickets: set-up: e2e-person's run ${PERSON_RUN_ID} is RUNNING"
  else
    fail "tickets: set-up: e2e-person's run ${PERSON_RUN_ID} did not reach RUNNING (state=${s2:-none})"
    return 1
  fi

  # P4, row 16: exec exits 0, then 3, on a ticket with no key.
  out=$(pwardyn run exec "${PERSON_RUN_ID}" -- echo wardyn-ticket-exec-ok </dev/null 2>"${TMPDIR}/t-exec0.err"); rc=$?
  if [[ "${rc}" -eq 0 && "${out}" == *wardyn-ticket-exec-ok* ]]; then
    pass "tickets: exec exits 0 with no registered key, stdout through (P4, row 16)"
  else
    fail "tickets: exec zero-exit (P4, row 16): rc=${rc} out=${out} err=$(cat "${TMPDIR}/t-exec0.err")"
  fi
  pwardyn run exec "${PERSON_RUN_ID}" -- sh -c 'exit 3' </dev/null >/dev/null 2>"${TMPDIR}/t-exec3.err"; rc=$?
  if [[ "${rc}" -eq 3 ]]; then
    pass "tickets: exec exit 3 propagated exactly (P4, row 16)"
  else
    fail "tickets: exec exit 3 (P4, row 16): got rc=${rc}, want 3: $(cat "${TMPDIR}/t-exec3.err")"
  fi

  # Row 25: forward 3000 works; a second port on the same ticket is refused. Two echo listeners, 3000 and 5000, so
  # a refusal can only be the ticket's.
  out=$(pwardyn run exec "${PERSON_RUN_ID}" -- sh -c 'nohup socat TCP-LISTEN:3000,reuseaddr,fork EXEC:/bin/cat >/tmp/e2e-t3000.log 2>&1 </dev/null & nohup socat TCP-LISTEN:5000,reuseaddr,fork EXEC:/bin/cat >/tmp/e2e-t5000.log 2>&1 </dev/null & sleep 1; echo listeners-started' </dev/null 2>"${TMPDIR}/t-listen.err")
  [[ "${out}" == *listeners-started* ]] || fail "tickets: forward set-up: listeners did not start: ${out} $(cat "${TMPDIR}/t-listen.err")"
  a_port="$(pick_free_port "${stack_ports[@]}")"
  # Not through pwardyn: a background function would leave TFWD_PID naming a subshell, not the process to stop.
  WARDYN_URL="${BASE}" WARDYN_TOKEN="${PERSON_TOKEN}" timeout 90 env -u WARDYN_ADMIN_TOKEN "${TCLI}" \
    run forward "${PERSON_RUN_ID}" "${a_port}:3000" </dev/null >"${TMPDIR}/t-forward.log" 2>&1 &
  TFWD_PID=$!
  reply=""
  for _ in $(seq 1 40); do
    reply="$(probe_port "${a_port}" wardyn-ticket-forward-probe)"
    [[ "${reply}" == "wardyn-ticket-forward-probe" ]] && break
    sleep 0.5
  done
  if [[ "${reply}" == "wardyn-ticket-forward-probe" ]]; then
    pass "tickets: forward 3000 round-trips through the sandbox's loopback on a ticket (row 25)"
  else
    fail "tickets: forward 3000 (row 25): probe echoed '${reply}' ($(cat "${TMPDIR}/t-forward.log"))"
  fi
  # Reconnect: once the forward has been up past the 10s settle, end the CLI's ssh child; the forward must come back
  # on a fresh ticket (a reused one is refused by the door).
  sleep 12
  fwd_cli="$(pgrep -P "${TFWD_PID}" | head -1)"
  fwd_ssh="$(pgrep -x ssh -P "${fwd_cli:-0}" | head -1)"
  [[ -n "${fwd_ssh}" ]] || fail "tickets: reconnect: no ssh child under the forward (cli ${fwd_cli:-none})"
  kill "${fwd_ssh}" 2>/dev/null || true
  reconnected=1
  for _ in $(seq 1 40); do
    if [[ "$(probe_port "${a_port}" wardyn-ticket-forward-probe)" == "wardyn-ticket-forward-probe" ]] \
       && grep -q "reconnecting in" "${TMPDIR}/t-forward.log"; then
      reconnected=0; break
    fi
    sleep 0.5
  done
  if [[ "${reconnected}" -eq 0 ]]; then
    pass "tickets: run forward reconnected after its connection ended, on a new ticket"
  else
    fail "tickets: reconnect: log: $(tr '\n' '|' < "${TMPDIR}/t-forward.log")"
  fi
  sleep 2
  kill "${TFWD_PID}" >/dev/null 2>&1 || true
  wait "${TFWD_PID}" 2>/dev/null || true
  TFWD_PID=""
  # The second port: one ssh holding two -L on a proxy that mints a ticket for port 3000 alone.
  a_port="$(pick_free_port "${stack_ports[@]}")"
  b_port="$(pick_free_port "${stack_ports[@]}" "${a_port}")"
  WARDYN_URL="${BASE}" WARDYN_TOKEN="${PERSON_TOKEN}" timeout 90 env -u WARDYN_ADMIN_TOKEN ssh \
    "${SSH_OPTS[@]}" -o ControlPath=none -o ExitOnForwardFailure=yes -N \
    -L "127.0.0.1:${a_port}:127.0.0.1:3000" -L "127.0.0.1:${b_port}:127.0.0.1:5000" \
    -o "ProxyCommand=${TCLI} run ssh-proxy ${PERSON_RUN_ID} --for forward --ports 3000" \
    "${PERSON_RUN_ID}@127.0.0.1" </dev/null >"${TMPDIR}/t-forward2.log" 2>&1 &
  TSSH_PID=$!
  reply=""
  for _ in $(seq 1 40); do
    reply="$(probe_port "${a_port}" wardyn-ticket-forward-probe)"
    [[ "${reply}" == "wardyn-ticket-forward-probe" ]] && break
    sleep 0.5
  done
  out="$(probe_port "${b_port}" wardyn-ticket-second-port)"
  sleep 2
  # An empty reply alone could be a dead listener: the gateway's own refusal row for port 5000 must exist too.
  n="$(wait_ticket_audit '.action=="ssh.channel.reject" and .data.reason=="ticket_port" and .data.port==5000')"
  if [[ "${reply}" == "wardyn-ticket-forward-probe" && -z "${out}" && "${n}" -ge 1 ]]; then
    pass "tickets: a second port (5000) on the same ticket is refused by the gateway (ticket_port row) while 3000 works (row 25)"
  else
    fail "tickets: second port (row 25): port 3000 echoed '${reply}', port 5000 echoed '${out}', ticket_port rows for 5000: ${n} ($(cat "${TMPDIR}/t-forward2.log"))"
  fi
  kill "${TSSH_PID}" >/dev/null 2>&1 || true
  wait "${TSSH_PID}" 2>/dev/null || true
  TSSH_PID=""

  # P7, S1: a shell on a ticket. ssh(1) sends no pty-req without a terminal, so this is a shell with no pty.
  printf 'exit 0\n' | pwardyn run ssh "${PERSON_RUN_ID}" >"${TMPDIR}/t-shell.log" 2>&1; rc=$?
  if [[ "${rc}" -eq 0 ]]; then
    pass "tickets: printf 'exit 0' | wardyn run ssh exits 0 with no registered key (P7, S1)"
  else
    fail "tickets: wardyn run ssh (P7, S1): rc=${rc}: $(cat "${TMPDIR}/t-shell.log")"
  fi

  # P9, S2: wardyn sync of a two-file folder, then each file read back over a ticket exec.
  mkdir -p "${TMPDIR}/t-sync-src"
  printf 'alpha-wardyn-sync\n' >"${TMPDIR}/t-sync-src/a.txt"
  printf 'bravo-wardyn-sync\n' >"${TMPDIR}/t-sync-src/b.txt"
  pwardyn run exec "${PERSON_RUN_ID}" -- mkdir -p /home/agent/e2e-sync </dev/null >/dev/null 2>&1
  pwardyn sync --remote-dir /home/agent/e2e-sync "${PERSON_RUN_ID}" "${TMPDIR}/t-sync-src" </dev/null >"${TMPDIR}/t-sync.log" 2>&1; rc=$?
  n=0
  for p in a b; do
    out=$(pwardyn run exec "${PERSON_RUN_ID}" -- cat "/home/agent/e2e-sync/${p}.txt" </dev/null 2>/dev/null)
    [[ "${out}" == "$(cat "${TMPDIR}/t-sync-src/${p}.txt")" ]] && n=$((n + 1))
  done
  if [[ "${rc}" -eq 0 && "${n}" -eq 2 ]]; then
    pass "tickets: wardyn sync of a two-file folder lands both files, no registered key (P9, S2)"
  else
    fail "tickets: wardyn sync (P9, S2): rc=${rc} files_matching=${n}/2: $(cat "${TMPDIR}/t-sync.log")"
  fi

  # Rows 17-19: a ticket at the wrong door, and a spent one. A GET with no WebSocket upgrade still redeems (and
  # burns) the ticket at the door, which is how a ticket is spent without a client.
  tk="$(mint_ticket ssh-exec)" || tk=""
  s1=$(curl -sS --max-time 30 -o /dev/null -w '%{http_code}' -H "Wardyn-Ticket: ${tk}" "${BASE}/api/v1/runs/${PERSON_RUN_ID}/ssh")
  s2=$(curl -sS --max-time 30 -o "${TMPDIR}/door.json" -w '%{http_code}' -H "Wardyn-Ticket: ${tk}" "${BASE}/api/v1/runs/${PERSON_RUN_ID}/ssh")
  if [[ -n "${tk}" && "${s1}" == "426" && "${s2}" == "403" && "$(jq -r '.reason' "${TMPDIR}/door.json")" == "ui_gateway_ticket_invalid" ]]; then
    pass "tickets: a replayed ssh-exec ticket at /ssh is refused 403 ui_gateway_ticket_invalid (row 17; the first redeem passed every check and lacked only the upgrade, 426)"
  else
    fail "tickets: replayed ssh-exec ticket (row 17): minted=$([[ -n "${tk}" ]] && echo yes || echo no) first=${s1} replay=${s2} body=$(cat "${TMPDIR}/door.json")"
  fi
  tk="$(mint_ticket)" || tk=""
  s1=$(curl -sS --max-time 30 -o "${TMPDIR}/door.json" -w '%{http_code}' -H "Wardyn-Ticket: ${tk}" "${BASE}/api/v1/runs/${PERSON_RUN_ID}/ssh")
  if [[ -n "${tk}" && "${s1}" == "403" && "$(jq -r '.reason' "${TMPDIR}/door.json")" == "ui_gateway_ticket_invalid" ]]; then
    pass "tickets: a terminal ticket at /ssh is refused 403 ui_gateway_ticket_invalid (row 18)"
  else
    fail "tickets: terminal ticket at /ssh (row 18): minted=$([[ -n "${tk}" ]] && echo yes || echo no) status=${s1} body=$(cat "${TMPDIR}/door.json"), want 403 ui_gateway_ticket_invalid"
  fi
  tk="$(mint_ticket ssh-exec)" || tk=""
  s1=$(curl -sS --max-time 30 -o "${TMPDIR}/door.json" -w '%{http_code}' "${BASE}/api/v1/runs/${PERSON_RUN_ID}/attach?ticket=${tk}")
  if [[ -n "${tk}" && "${s1}" == "403" && "$(jq -r '.reason' "${TMPDIR}/door.json")" == "ui_gateway_ticket_invalid" ]]; then
    pass "tickets: an ssh ticket at /attach is refused 403 ui_gateway_ticket_invalid (row 19)"
  else
    fail "tickets: ssh ticket at /attach (row 19): minted=$([[ -n "${tk}" ]] && echo yes || echo no) status=${s1} body=$(cat "${TMPDIR}/door.json"), want 403 ui_gateway_ticket_invalid"
  fi

  # Row 23: a shell request on an ssh-exec connection. ssh-proxy asks for an exec ticket; ssh -T then asks for a shell.
  out=$(printf 'echo wardyn-ticket-shell-marker\n' | pssh "${SSH_OPTS[@]}" -o ControlPath=none -T \
    -o "ProxyCommand=${TCLI} run ssh-proxy ${PERSON_RUN_ID} --for exec" "${PERSON_RUN_ID}@127.0.0.1" 2>&1); rc=$?
  # Only the gateway's own refusal counts: its sentence on stderr and exit status 1. A failed connection exits 255.
  if [[ "${rc}" -eq 1 && "${out}" == *"was issued for one command and does not open a terminal"* && "${out}" != *wardyn-ticket-shell-marker* ]]; then
    pass "tickets: a shell request on an ssh-exec connection gets the gateway's refusal (rc=1) and nothing ran (row 23)"
  else
    fail "tickets: shell on an ssh-exec connection (row 23): rc=${rc} out=${out}"
  fi

  # P10: --key skips the ticket. The person has no registered key, so the key path stops at its own one line;
  # a ticket would have connected.
  out=$(pwardyn run exec --key "${PERSON_RUN_ID}" -- echo wardyn-key-path </dev/null 2>&1); rc=$?
  if [[ "${rc}" -ne 0 && "${out}" == *"no SSH key is registered"* && "${out}" != *wardyn-key-path* ]]; then
    pass "tickets: --key with tickets on takes the key path: no registered key, so it stops, no ticket used (P10)"
  else
    fail "tickets: --key with tickets on (P10): rc=${rc} out=${out}"
  fi

  # Audit: ssh.authenticate success with auth=ticket for each connect, and the two refusals the rows above caused.
  # Rows land a moment after the connection, so each count is read for up to five seconds.
  for p in ssh-exec ssh-forward ssh-shell ssh-sync; do
    n="$(wait_ticket_audit ".action==\"ssh.authenticate\" and .outcome==\"success\" and .data.auth==\"ticket\" and .data.purpose==\"${p}\"")"
    if [[ "${n}" -ge 1 ]]; then
      pass "tickets: audit: ${n} ssh.authenticate success row(s) with auth=ticket, purpose ${p}"
    else
      fail "tickets: audit: no ssh.authenticate success row with auth=ticket, purpose ${p}"
    fi
  done
  n="$(wait_ticket_audit '.action=="ssh.channel.reject" and .data.reason=="ticket_port" and .data.port==5000')"
  if [[ "${n}" -ge 1 ]]; then
    pass "tickets: audit: ${n} ssh.channel.reject row(s), reason ticket_port, port 5000 (row 25)"
  else
    fail "tickets: audit: no ssh.channel.reject row with reason ticket_port and port 5000 (row 25)"
  fi
  n="$(wait_ticket_audit '.action=="ssh.channel.reject" and .data.reason=="ticket_purpose" and .data.purpose=="ssh-exec" and .data.channel_type=="shell"')"
  if [[ "${n}" -ge 1 ]]; then
    pass "tickets: audit: ${n} ssh.channel.reject row(s), reason ticket_purpose, purpose ssh-exec, channel shell (row 23)"
  else
    fail "tickets: audit: no ssh.channel.reject row with reason ticket_purpose, purpose ssh-exec, channel shell (row 23)"
  fi
}
ssh_tickets_block || fail "tickets: the block stopped at its set-up (see the line above)"

# ── summary ───────────────────────────────────────────────────────────────────
if [[ "${FAILED}" -eq 0 ]]; then
  log "SSH E2E: PASS (all checks above passed)"
else
  printf '\033[1;31m[error]\033[0m %s\n' "SSH E2E: FAIL (see [FAIL] lines above)" >&2
fi
exit "${FAILED}"
