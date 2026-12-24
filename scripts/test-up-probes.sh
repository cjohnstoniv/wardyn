#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Daemon-free, network-free regression coverage for HOW scripts/up.sh asks the
# running wardynd container a question — the post-boot probe block in cmd_up.
#
# THE regression this pins (ADV2-01 / ADV2-02): those probes ran a throwaway
# curl container on the compose network with no headers at all, so every
# request arrived at wardynd with `Host: wardynd:8080` and no credential. In
# local mode that is a 403 from the DNS-rebinding Host guard (isLoopbackHost,
# internal/api/http.go) and in token mode a 401 from humanOrAdminAuth — on
# EVERY `make setup`, in EVERY compose posture. So the "no-auth gate REJECTED a
# non-loopback peer" warning fired unconditionally (it could never say OK, and
# could therefore never detect the forwarder regression it exists to detect),
# and the post-boot LLM-ready policy re-pick behind /api/v1/setup/status was
# unreachable dead code.
#
# Both are ONE cause — a probe from a non-loopback peer against loopback-only
# gates — so there is now ONE way to ask: up.sh's wardynd_probe(). This file
# EXTRACTS that function straight from scripts/up.sh (same live-source pattern
# as scripts/test-up-policy.sh) and drives it against a `docker` stub on PATH
# that emulates wardynd's auth middleware for a request arriving from a
# non-loopback peer. No daemon, no network, no compose stack.
#
# Usage: scripts/test-up-probes.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
UP_SH="${REPO_ROOT}/scripts/up.sh"
# doctor's half of up.sh lives in a sourced sibling (file-size-gate split).
DOCTOR_SH="${REPO_ROOT}/scripts/lib/up-doctor.sh"

# shellcheck source=lib/common.sh
. "${REPO_ROOT}/scripts/lib/common.sh"  # env_get / env_set

fail() { echo "test-up-probes: FAIL: $*" >&2; exit 1; }
pass() { echo "PASS  $*"; }

dir="$(mktemp -d)"; trap 'rm -rf "${dir}"' EXIT

# ── the `docker` stub: wardynd's auth middleware, from a non-loopback peer ───
# Mirrors internal/api/http.go's LocalMode branch (peer gate, then Host gate)
# and the humanOrAdminAuth group's bearer check, and speaks curl's
# `-w '\n%{http_code}'` output encoding (body, newline, status; no trailing
# newline). The peer is ALWAYS non-loopback here — that is the whole fixture:
# a container on the compose bridge, exactly like the docker gateway a real
# host UI/CLI request arrives as.
mkdir -p "${dir}/bin"
cat > "${dir}/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -u
# ensure_image (scripts/lib/common.sh) asks whether the digest-pinned probe
# image is already local before the run. It is, here — so the pull arm below is
# never taken and `docker run --pull=never` resolves nothing at probe time.
case "${1:-}" in
  image) [[ "${2:-}" == inspect ]] && exit 0; echo "stub docker: unexpected image subcommand: $*" >&2; exit 96 ;;
  pull)  echo "stub docker: pulled an image that was already present: $*" >&2; exit 95 ;;
esac
[[ "${1:-}" == "run" ]] || { echo "stub docker: unexpected subcommand: $*" >&2; exit 99; }

# ── alpine:3.20 -> doctor's socket-mountability probe ───────────────────────
# Emulates the ONE daemon behaviour that matters here: a bind-mount SOURCE that
# does not exist is MATERIALIZED as a (root-owned) directory before the
# container starts. The container command is then run on the host with the
# container path mapped back through the mount.
if printf '%s\n' "$@" | grep -qx 'alpine:3.20'; then
  src=""; dst=""; cargs=(); seen_img=0
  while [[ $# -gt 0 ]]; do
    case "$1" in
      -v) spec="$2"; src="${spec%%:*}"; rest="${spec#*:}"; dst="${rest%%:*}"
          [[ -e "${src}" ]] || mkdir -p "${src}"   # <- docker materializes it
          shift 2 ;;
      alpine:3.20) seen_img=1; shift ;;
      *) if [[ ${seen_img} == 1 ]]; then cargs+=("${1/#${dst}//${src#/}}"); fi; shift ;;
    esac
  done
  [[ "${cargs[0]:-}" == "test" ]] || { echo "stub docker: unexpected probe cmd: ${cargs[*]:-}" >&2; exit 97; }
  exec "${cargs[@]}"
fi

# Every probe's argv is kept: whatever lands there is readable by every local user (ps).
printf '%s\n' "$*" >> "${PROBE_LOG:-/dev/null}.argv"
host=""; auth=""; url=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -H) case "${2:-}" in
          Host:*)          host="${2#Host: }" ;;
          Authorization:*) auth="${2#Authorization: }" ;;
          @-) while IFS= read -r h; do   # curl reads one header per stdin line
                case "${h}" in Authorization:*) auth="${h#Authorization: }" ;; esac
              done ;;
        esac
        shift 2 ;;
    http://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
[[ -n "${url}" ]] || { echo "stub docker: no URL in probe args" >&2; exit 98; }
# curl's default Host is the URL authority — what an unheadered probe sends.
rest="${url#http://}"
if [[ -z "${host}" ]]; then host="${rest%%/*}"; fi
path="/${rest#*/}"
printf '%s %s\n' "${path}" "${auth:-none}" >> "${PROBE_LOG:-/dev/null}.auth"
emit() { printf '%s\n%s' "$1" "$2"; exit 0; }

if [[ "${GATE_LOCAL_MODE}" == "true" ]]; then
  [[ "${GATE_TRUST_FORWARDER}" == "true" ]] \
    || emit '{"error":"Local mode: request peer is not loopback (bind wardynd to 127.0.0.1, set WARDYN_LOCAL_TRUST_FORWARDER when behind a loopback-only publish, or configure auth)"}' 403
  case "${host%%:*}" in
    127.0.0.1|localhost|'[::1]'|'::1') ;;
    *) emit '{"error":"Local mode: request Host is not loopback (DNS-rebinding guard)"}' 403 ;;
  esac
elif [[ "${path}" != "/healthz" ]]; then
  # humanOrAdminAuth: /api/v1/** needs a credential when local mode is off.
  [[ "${auth}" == "Bearer ${GATE_TOKEN}" ]] || emit '{"error":"missing bearer token"}' 401
fi

case "${path}" in
  /healthz)              emit 'ok' 200 ;;
  /api/v1/setup/status)  emit '{"ready":true,"llm_ready":true,"providers":[]}' 200 ;;
  /api/v1/me)            emit '{"principal":"local:operator","role":"admin"}' 200 ;;
  *)                     emit '{"error":"not found"}' 404 ;;
esac
STUB
chmod +x "${dir}/bin/docker"
PATH="${dir}/bin:${PATH}"; export PATH

# ── 1) structural: ONE way to ask, and it sends a loopback Host ─────────────
# The two Highs were one cause, so the fix is one call path. Anything that
# reintroduces a bare in-network curl (or drops the Host override from the one
# that remains) puts the unconditional-403 bug straight back.
raw_probes="$(grep -n 'curlimages/curl' "${UP_SH}" || true)"
[ "$(printf '%s' "${raw_probes}" | grep -c . || true)" = "1" ] || {
  echo "--- in-network curl invocations found in scripts/up.sh ---" >&2
  printf '%s\n' "${raw_probes}" >&2
  fail "scripts/up.sh must reach wardynd through wardynd_probe() ONLY (found $(printf '%s' "${raw_probes}" | grep -c . || true) raw curlimages/curl invocations); each bare one asks from a non-loopback peer with no loopback Host and is answered 403/401 on every \`make setup\` (ADV2-01/ADV2-02)"
}

grep -qE '^wardynd_probe\(\) \{' "${UP_SH}" \
  || fail "scripts/up.sh has no wardynd_probe() — the post-boot probes must go through ONE helper that sends the loopback Host + bearer the gates require (ADV2-01/ADV2-02)"

probe_body="$(sed -n '/^wardynd_probe() {/,/^}/p' "${UP_SH}")"
printf '%s' "${probe_body}" | grep 'curlimages/curl' >/dev/null \
  || fail "the surviving curlimages/curl invocation is not inside wardynd_probe()"
printf '%s' "${probe_body}" | grep -E -- '-H "Host: (127\.0\.0\.1|localhost|\[::1\])' >/dev/null \
  || fail "wardynd_probe() does not override Host with a loopback authority — local mode's DNS-rebinding guard 403s the Docker-DNS authority 'wardynd:8080' (ADV2-01)"

# ...and that ONE reference must be DIGEST-pinned and run --pull=never (F006 /
# F010 / F152). This container is placed ON wardyn-internal — the network where
# WARDYN_LOCAL_TRUST_FORWARDER makes the control-plane API answer with no
# credential — three times on every `make setup`. curlimages/curl is a community
# Docker Hub repository, so `:latest` there is re-pointable by whoever holds
# that account, and each `up` would silently fetch whatever it points at today.
printf '%s' "${probe_body}" | grep -E 'curlimages/curl@sha256:[0-9a-f]{64}' >/dev/null \
  || fail "wardynd_probe()'s curl image is not digest-pinned — a floating community tag is resolved fresh on every \`make setup\` and run ON wardyn-internal, where the local-mode forwarder answers the control-plane API with no credential (F006/F010/F152)"
printf '%s' "${probe_body}" | grep -- '--pull=never' >/dev/null \
  || fail "wardynd_probe()'s docker run does not pass --pull=never — the digest pin only binds if the run itself resolves nothing at probe time (F006/F010/F152)"
eval "${probe_body}"

# ── 2) local mode (the default compose posture): the probe must answer 200 ──
env_file="${dir}/.env"
: > "${env_file}"
export GATE_LOCAL_MODE=true GATE_TRUST_FORWARDER=true GATE_TOKEN=demo-admin-token

got="$(wardynd_probe "${env_file}" /api/v1/me | tail -n1)"
[ "${got}" = "200" ] || fail "local-mode no-auth gate probe got HTTP ${got}, want 200 — up.sh's 'gate REJECTED a non-loopback peer' warning fires on every \`make setup\` and the probe can never confirm a healthy gate (ADV2-01)"

got="$(wardynd_probe "${env_file}" /healthz | tail -n1)"
[ "${got}" = "200" ] || fail "sandbox -> control-plane /healthz probe got HTTP ${got}, want 200"

# ...and it must still DETECT the regression it exists to detect: with the
# forwarder off, the peer gate rejects and the probe reports that 403.
GATE_TRUST_FORWARDER=false
got="$(wardynd_probe "${env_file}" /api/v1/me | tail -n1)"
[ "${got}" = "403" ] || fail "with WARDYN_LOCAL_TRUST_FORWARDER off the probe got HTTP ${got}, want 403 — the loopback-Host override must not paper over the PEER gate this smoke exists to test"
GATE_TRUST_FORWARDER=true

# ── 3) token mode (local mode off, no OIDC): the bearer is what answers ─────
export GATE_LOCAL_MODE=false GATE_TOKEN=s3cret-admin-token
env_set "${env_file}" WARDYN_ADMIN_TOKEN s3cret-admin-token
got="$(wardynd_probe "${env_file}" /api/v1/setup/status | tail -n1)"
[ "${got}" = "200" ] || fail "token-mode probe got HTTP ${got}, want 200 — /api/v1/setup/status is in the humanOrAdminAuth group and needs the WARDYN_ADMIN_TOKEN from .env (ADV2-02)"

# A .env with no token at all must still answer: compose boots wardynd with
# "${WARDYN_ADMIN_TOKEN:-demo-admin-token}", so the helper's fallback has to be
# that same default or the probe 401s on a stock stack.
env_file2="${dir}/.env2"; : > "${env_file2}"
GATE_TOKEN=demo-admin-token
got="$(wardynd_probe "${env_file2}" /api/v1/setup/status | tail -n1)"
[ "${got}" = "200" ] || fail "token-mode probe with no WARDYN_ADMIN_TOKEN in .env got HTTP ${got}, want 200 — the fallback must mirror docker-compose.yaml's own :-demo-admin-token default"

# A token that does NOT match what wardynd booted with is a real, reportable
# problem, not a silent one.
GATE_TOKEN=some-other-token
got="$(wardynd_probe "${env_file}" /api/v1/me | tail -n1)"
[ "${got}" = "401" ] || fail "a mismatched admin token got HTTP ${got}, want 401"
grep -q '      401)' "${UP_SH}" \
  || fail "scripts/up.sh's local-mode gate smoke has no 401 arm — a token-mode mismatch falls into the generic 'inconclusive, check logs' branch (ADV2-01: the branches must distinguish healthy from broken)"

# The bearer reaches wardynd on stdin, never on the docker argv (readable by every local user),
# and the unauthenticated /healthz is sent none at all.
export PROBE_LOG="${dir}/probe"; rm -f "${PROBE_LOG}".*
GATE_TOKEN=s3cret-admin-token
got="$(wardynd_probe "${env_file}" /api/v1/me | tail -n1)"
[ "${got}" = "200" ] || fail "the stdin bearer did not answer the token-mode gate (HTTP ${got})"
wardynd_probe "${env_file}" /healthz >/dev/null
grep -q 's3cret-admin-token' "${PROBE_LOG}.argv" && fail "wardynd_probe put the admin token on the docker argv: $(cat "${PROBE_LOG}.argv")"
grep -qx '/healthz none' "${PROBE_LOG}.auth" || fail "wardynd_probe sent a credential to /healthz: $(cat "${PROBE_LOG}.auth")"
unset PROBE_LOG

# Token mode survives a re-run: an explicit WARDYN_LOCAL_MODE=false stays false, while a fresh .env
# (or one already in local mode) gets local no-auth.
eval "$(sed -n '/^local_mode_for_no_issuer() {/,/^}/p' "${UP_SH}")"
for v in false False 0 off; do
  printf 'WARDYN_LOCAL_MODE=%s\n' "${v}" > "${dir}/lm.env"
  local_mode_for_no_issuer "${dir}/lm.env" >/dev/null 2>&1
  [ "$(env_get "${dir}/lm.env" WARDYN_LOCAL_MODE)" = "${v}" ] || fail "a re-run overwrote WARDYN_LOCAL_MODE=${v} (token mode) with $(env_get "${dir}/lm.env" WARDYN_LOCAL_MODE)"
done
for v in "" true; do
  if [ -n "${v}" ]; then printf 'WARDYN_LOCAL_MODE=%s\n' "${v}" > "${dir}/lm.env"; else printf '# WARDYN_LOCAL_MODE=true\n' > "${dir}/lm.env"; fi
  local_mode_for_no_issuer "${dir}/lm.env" >/dev/null 2>&1
  [ "$(env_get "${dir}/lm.env" WARDYN_LOCAL_MODE)" = "true" ] || fail "a .env with WARDYN_LOCAL_MODE='${v}' did not get local no-auth"
done
grep -q '^    local_mode_for_no_issuer "${ENV_FILE}"$' "${UP_SH}" || fail "cmd_up no longer calls local_mode_for_no_issuer when no issuer is set"

# ── 4) end to end: the LLM-ready re-pick is reachable again ────────────────
# ADV2-02's actual consequence. llm_ready_from_probe only trusts a 200, so
# before the fix this fed on a 403/401 body forever and the ceiling stayed
# wedged on demo.json no matter what model path the operator configured.
eval "$(sed -n '/^llm_ready_from_status() {/,/^}/p' "${UP_SH}")"
eval "$(sed -n '/^llm_ready_from_probe() {/,/^}/p' "${UP_SH}")"
export GATE_LOCAL_MODE=true GATE_TRUST_FORWARDER=true GATE_TOKEN=demo-admin-token
got="$(llm_ready_from_probe "$(wardynd_probe "${env_file}" /api/v1/setup/status)")"
[ "${got}" = "1" ] || fail "a healthy stack reporting llm_ready:true did not drive the post-boot policy re-pick (llm_ready_from_probe gave '${got}') — the re-pick is still unreachable (ADV2-02)"

# ── 5) every host-side health probe is TIME-BOUNDED (perf-2:perf2-C1) ──────
# cmd_up's health wait advertises a 390s deadline, and common.sh's
# wait_healthy/wait_down carry their own TRIES budgets — but an unbounded curl
# against a peer that ACCEPTS the connection and never replies blocks forever,
# so the loop never reaches its second attempt and the budget is fiction.
# `make setup` hangs with no ceiling at all.
unbounded=""
for f in "${UP_SH}" "${REPO_ROOT}/scripts/lib/common.sh"; do
  while IFS= read -r line; do
    case "${line}" in
      *'-m '*|*'--max-time'*|*'#'*) ;;
      *) unbounded="${unbounded}${f}:${line}"$'\n' ;;
    esac
  done < <(grep -n 'curl -fsS' "${f}" | grep -v '^[0-9]*:[[:space:]]*#' || true)
done
[ -z "${unbounded}" ] || {
  echo "--- unbounded curl probes ---" >&2
  printf '%s' "${unbounded}" >&2
  fail "every host-side curl probe must carry a max-time bound (-m); a stalled-but-accepting peer otherwise blocks the poll loop past its advertised ceiling forever (perf2-C1)"
}

# #2223: the wait is wardynd's own boot budget (90s connect + the default 300s WARDYN_MIGRATE_TIMEOUT, the sum
# setup.sh's host-mode wait and the chart's startupProbe use), not ~2 minutes: a shorter one fails the stack
# while a slow migration is still working and skips the runner limits, probes and image builds after it.
# The 390 is read from the source, not copied here, and the wait keeps time with `date +%s` (POSIX), never bash's
# SECONDS: under dash or busybox ash SECONDS is an ordinary unset variable, so `set -u` aborts the wait.
_budget="$(sed -n 's/^  _deadline=\$(( \$(date +%s) + \([0-9][0-9]*\) ))$/\1/p' "${UP_SH}")"
[ "${_budget}" = 390 ] \
  || fail "cmd_up's health wait is no longer a 390s date-based deadline - it gives up before wardynd's 390s boot budget while a migration is still running (#2223)"
grep -q '^    _now=$(date +%s)$' "${UP_SH}" && grep -q '"${_now}" -ge "${_deadline}"' "${UP_SH}" \
  || fail "cmd_up's health wait no longer reads date +%s into _now (so set -e aborts if date fails) before comparing it with its deadline (#2223)"
grep -q 'still waiting on wardynd' "${UP_SH}" \
  || fail "cmd_up's 390s health wait prints no progress line, so a long migration reads as a hang (#2223)"

grep -q '_cid=$(compose ps -q wardynd 2>/dev/null || true)$' "${UP_SH}" || fail "cmd_up no longer reads the wardynd container id the way this guard expects"
# CAPTURE, THEN MATCH — never `awk | grep -q` under `pipefail`: `grep -q`
# exits on its first match while awk is still writing, awk takes SIGPIPE, and
# pipefail reports the pipeline failed even when the match was found.
_health_wait_loop="$(awk '/^  until \{ \[ -n "\$\{_cid\}"/,/^  done$/' "${UP_SH}")"
grep -q 'compose ps -q wardynd' <<<"${_health_wait_loop}" \
  || fail "cmd_up's health-wait loop never re-reads _cid — an empty first capture (slow daemon, right after \`compose up -d\`) wedges the wait on the host-curl arm for its whole budget (perf2-C1)"

# #3518: run the REAL health wait (extracted live from up.sh) under dash with SECONDS unset and `set -eu`, against a
# stubbed docker/curl and a stub clock that sleep advances (no daemon, no network, no real 390s wait).
# CI must have dash (ubuntu runners ship it); a laptop without it skips only (a), (b) and (c).
_have_dash=1
command -v dash >/dev/null 2>&1 || {
  [ "${GITHUB_ACTIONS:-}" != true ] || fail "dash is not installed, so the POSIX health-wait pins cannot run (ubuntu runners ship it)"
  _have_dash=0
}
_wait_body="$(awk '/^  _deadline=/,/^  log "wardynd is healthy"/' "${UP_SH}")"
grep -q '^  log "wardynd is healthy"$' <<<"${_wait_body}" || fail "cannot extract cmd_up's health wait from up.sh (the pins below need it)"
# run_wait <healthy-after-N-inspects|never> [date-ok-calls]: output in _wait_out, exit status in _wait_rc. $1 and $2 are
# baked into the docker and date stubs; with $2 set, date fails after that many calls, and sleep aborts the harness
# with a distinct marker after 400 calls so a wait with no ceiling cannot hang the test.
run_wait() {
  printf '%s\n' 1000 > "${dir}/clock"; : > "${dir}/inspects"; : > "${dir}/dates"; : > "${dir}/sleeps"
  cat > "${dir}/wait.sh" <<HARNESS
log() { echo "log: \$*"; }
die() { echo "die: \$*" >&2; exit 1; }
compose() { :; }
curl() { return 22; }
sleep() {
  echo x >> "${dir}/sleeps"
  [ "\$(wc -l < "${dir}/sleeps")" -le 400 ] || { echo SLEEP-CEILING-HIT; exit 99; }
  echo \$(( \$(cat "${dir}/clock") + 2 )) > "${dir}/clock"
}
date() {
  echo x >> "${dir}/dates"
  if [ "${2:-0}" != 0 ] && [ "\$(wc -l < "${dir}/dates")" -gt "${2:-0}" ]; then return 1; fi
  cat "${dir}/clock"
}
docker() {
  echo x >> "${dir}/inspects"
  if [ "$1" = never ] || [ "\$(wc -l < "${dir}/inspects")" -le "$1" ]; then echo starting; else echo healthy; fi
}
_cid=abc; _url=http://localhost:8080; COMPOSE_FILE=stub.yml
${_wait_body}
echo POST-WAIT-REACHED
HARNESS
  _wait_rc=0
  _wait_out="$(env -u SECONDS dash -eu "${dir}/wait.sh" 2>&1)" || _wait_rc=$?
}
if [ "${_have_dash}" = 1 ]; then
  run_wait 3
  { [ "${_wait_rc}" = 0 ] && grep -q 'POST-WAIT-REACHED' <<<"${_wait_out}" && grep -q 'wardynd is healthy' <<<"${_wait_out}"; } \
    || { echo "${_wait_out}" >&2; fail "(a) the health wait did not exit 0 and reach the post-wait marker when wardynd turned healthy on the 4th probe under dash -eu with SECONDS unset (#3518)"; }
  pass "(a) health wait under dash -eu: unhealthy probes, then healthy -> exit 0, post-wait marker reached"
  run_wait never
  { [ "${_wait_rc}" != 0 ] && grep -q 'did not become healthy within 390s' <<<"${_wait_out}" && ! grep -q 'POST-WAIT-REACHED' <<<"${_wait_out}"; } \
    || { echo "${_wait_out}" >&2; fail "(b) a stub clock past the 390s deadline did not die with the timeout message and skip the post-wait marker under dash -eu (#3518)"; }
  pass "(b) health wait under dash -eu: clock past the deadline -> die (nonzero), post-wait marker not reached"
  run_wait never 5
  { [ "${_wait_rc}" != 0 ] && ! grep -q 'POST-WAIT-REACHED' <<<"${_wait_out}" && ! grep -q 'SLEEP-CEILING-HIT' <<<"${_wait_out}"; } \
    || { echo "${_wait_out}" >&2; fail "(c) a date that fails mid-loop did not abort the health wait under dash -eu: the loop ran on with no ceiling (#3518)"; }
  pass "(c) health wait under dash -eu: date failing mid-loop -> nonzero abort, no unbounded wait"
else
  echo "SKIP  (a)/(b)/(c) health wait under dash: dash not installed (CI runs them)"
fi

# Behavioural proof against a real stalled peer: a listener that ACCEPTS and
# never replies. wait_healthy must return within its own budget, not hang.
port_file="$(mktemp)"
python3 - "${port_file}" <<'PYEOF' &
import socket, sys, time
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.bind(("127.0.0.1", 0))
with open(sys.argv[1], "w") as f:
    f.write(str(s.getsockname()[1]))
s.listen(8)
conns = []
deadline = time.time() + 120
while time.time() < deadline:
    try:
        s.settimeout(max(0.1, deadline - time.time()))
        conns.append(s.accept()[0])   # accepted, never answered
    except OSError:
        break
PYEOF
stall_pid=$!
trap 'kill "${stall_pid}" >/dev/null 2>&1 || true; rm -rf "${dir}" "${port_file}"' EXIT
for _ in $(seq 1 50); do [ -s "${port_file}" ] && break; sleep 0.1; done
stall_port="$(cat "${port_file}")"
[ -n "${stall_port}" ] || fail "test harness could not bind a stalled listener"

# PATH still carries the docker stub; wait_healthy uses curl only.
start="$(date +%s)"
rc=0
timeout 20 bash -c ". '${REPO_ROOT}/scripts/lib/common.sh'; wait_healthy 'http://127.0.0.1:${stall_port}' 1 1" || rc=$?
elapsed=$(( $(date +%s) - start ))
[ "${rc}" != "0" ]   || fail "wait_healthy reported a stalled-but-accepting peer as healthy"
[ "${rc}" != "124" ] || fail "wait_healthy did not return against a stalled-but-accepting peer — its curl is unbounded, so TRIES never expires and \`make setup\` waits forever (perf2-C1)"
[ "${elapsed}" -lt 15 ] || fail "wait_healthy took ${elapsed}s for a 1-try budget against a stalled peer — the curl bound is not effective (perf2-C1)"

kill "${stall_pid}" >/dev/null 2>&1 || true

# ── 6) doctor's socket probe MATERIALIZES nothing (correctness-1:C5) ───────
# `make doctor` advertises itself as a read-only preflight that "creates/changes
# nothing". Its socket-mountability probe named the socket path itself as the
# bind-mount SOURCE, and docker materializes a missing source as a root-owned
# DIRECTORY — so doctor left a directory sitting exactly where the socket is
# supposed to appear, on the Rancher-Desktop-shaped hosts the probe exists for.
eval "$(sed -n '/^sock_mountable() {/,/^}/p' "${DOCTOR_SH}")"
[ "$(type -t sock_mountable)" = "function" ] || fail "${DOCTOR_SH#"${REPO_ROOT}/"} has no sock_mountable() — doctor's socket-mountability probe must be extractable so its no-create contract can be pinned (C5)"

sockdir="${dir}/rd"; mkdir -p "${sockdir}"
missing="${sockdir}/docker.sock"
rc=0; sock_mountable "${missing}" || rc=$?
[ "${rc}" != "0" ] || fail "sock_mountable said a nonexistent socket is mountable"
[ ! -e "${missing}" ] || fail "doctor's socket probe CREATED $(ls -ld "${missing}" | awk '{print $1}') at ${missing} — it must never name a missing path as a bind-mount source (C5: 'read-only preflight — creates/changes nothing')"

# A parent that does not exist either is skipped outright, not conjured.
absent="${dir}/no-such-dir/docker.sock"
rc=0; sock_mountable "${absent}" || rc=$?
[ "${rc}" != "0" ] || fail "sock_mountable said a socket under a nonexistent parent is mountable"
[ ! -e "${dir}/no-such-dir" ] || fail "doctor's socket probe created the parent directory ${dir}/no-such-dir (C5)"

# ...and it must still say YES to a socket the daemon can actually see.
python3 - "${sockdir}/docker.sock" <<'PYEOF'
import socket, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(sys.argv[1])
PYEOF
sock_mountable "${sockdir}/docker.sock" || fail "sock_mountable did not recognise a real unix socket the daemon can see — the probe lost its whole purpose (C5)"
rm -f "${sockdir}/docker.sock"

# ── C1: the probe container's own failure is reported, not discarded ────────
# Moved here from scripts/test-claims-match-code.sh (#209 lane 2a): it drives
# wardynd_probe() (already extracted above) against a stub, which is a
# behaviour test, not a prose grep.
#
# `-m 5` bounds the CURL. It does not bound the image acquisition `docker run`
# performs first on a box that has never run this probe, and docker reports
# that acquisition — "Unable to find image … locally", a failed pull, "No such
# image" — ONLY on stderr. With that stderr sent to /dev/null, an unbounded
# registry fetch and an outright failure both arrived at the call sites as a
# bare HTTP `000`, which they go on to report as a wardynd problem ("check
# 'docker compose … logs wardynd'"). The operator is then reading daemon logs
# for a container-image problem.
#
# The stub below is that failure: exit 125 with docker's own message on stderr
# and nothing on stdout. The assertion is that the message SURVIVES.
mkdir -p "${dir}/c1-bin"
cat > "${dir}/c1-bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker: Error response from daemon: No such image: curlimages/curl:latest" >&2
exit 125
STUB
chmod +x "${dir}/c1-bin/docker"

: > "${dir}/c1.env"
PATH="${dir}/c1-bin:${PATH}" wardynd_probe "${dir}/c1.env" /api/v1/setup/status \
  >"${dir}/c1-probe.out" 2>"${dir}/c1-probe.err" || true

# stdout is still the documented fallback the call sites parse with `tail -n1`.
[ "$(tail -n1 "${dir}/c1-probe.out")" = "000" ] \
  || fail "wardynd_probe stdout was '$(tr -d '\n' <"${dir}/c1-probe.out")', want '000' — llm_ready_from_probe and the gate smoke both read the last stdout line"

# …and the CAUSE is no longer thrown away.
grep -q 'No such image' "${dir}/c1-probe.err" \
  || fail "wardynd_probe discarded the probe container's stderr — docker reports a missing/unfetchable curlimages/curl image ONLY there, so an unbounded pull and a failed one both reach cmd_up as a bare HTTP 000 it blames wardynd for (perf2-C3)"

# Pin the mechanism too: a re-added 2>/dev/null on the probe's docker run puts
# the whole defect straight back, and the behavioural case above would still
# pass against a stub that wrote nothing.
if printf '%s' "${probe_body}" | grep '2>/dev/null' >/dev/null; then
  fail "wardynd_probe redirects the probe container's stderr to /dev/null again (perf2-C3)"
fi
pass "C1 wardynd_probe reports the probe container's own failure and still yields 000"

# ── C4: the "cosign-signed, SBOM-attested" claim is made only when true ────
# Moved here from scripts/test-claims-match-code.sh (#209 lane 2a) — it drives
# up.sh's cosign_verify() against a stub `cosign`, a behaviour test. Security-
# relevant: the pull-first path extracts a binary from one of the images it
# checks and runs it ON THE HOST (seed_host_proxy).
#
# The pull-first path retagged five images fetched by TAG and then told the
# operator they were "cosign-signed, SBOM-attested — see docs/VERIFY.md", while
# that same page says "the installer verifies none of them". A binary is then
# extracted from one of those images and executed ON THE HOST (seed_host_proxy),
# so the claim is not decorative. Two halves, both asserted here: the check
# EXISTS and does what VERIFY.md s1/s2 tell an operator to do, and the claim is
# printed only where that check returned 0.
cv_body="$(sed -n '/^cosign_verify() {/,/^}/p' "${UP_SH}")"
[ -n "${cv_body}" ] || fail "scripts/up.sh has no cosign_verify() — the pull path announces 'cosign-signed, SBOM-attested' and nothing in the script verifies anything (F005/F100)"
printf '%s' "${cv_body}" | grep -- '--certificate-identity ' >/dev/null \
  || fail "cosign_verify() does not pin the certificate IDENTITY — a keyless signature verified against no identity says only 'somebody signed this' (docs/VERIFY.md s1)"
! printf '%s' "${cv_body}" | grep 'identity-regexp' >/dev/null \
  || fail "cosign_verify() pins a certificate identity REGEXP — a signature from any other release tag would pass for the version being installed (#1496)"
printf '%s' "${cv_body}" | grep 'verify-attestation' >/dev/null \
  || fail "cosign_verify() checks the signature but not the SBOM attestation — 'SBOM-attested' is half the claim being made (docs/VERIFY.md s2)"

# Drive it. cosign absent -> 2 (an ABSENT check, not a failed one); cosign
# present and refusing -> 1; cosign present and happy -> 0.
mkdir -p "${dir}/c4-cosign-bin"
eval "${cv_body}"
( PATH="${dir}/c4-empty"; export PATH; cosign_verify ghcr.io/x/y:1 0.8.3 ) && cv_rc=0 || cv_rc=$?
[ "${cv_rc}" = 2 ] || fail "cosign_verify returned ${cv_rc} with no cosign on PATH, want 2 — a missing tool must be distinguishable from a passing check, or 'verified' is announced on every box that has no cosign"

cat > "${dir}/c4-cosign-bin/cosign" <<'STUB'
#!/usr/bin/env bash
echo "$*" >> "$(dirname "$0")/argv"
[ -f "$(dirname "$0")/refuse" ] && exit 1
exit 0
STUB
chmod +x "${dir}/c4-cosign-bin/cosign"
( PATH="${dir}/c4-cosign-bin:${PATH}"; export PATH; cosign_verify ghcr.io/x/y:1 0.8.3 ) && cv_rc=0 || cv_rc=$?
[ "${cv_rc}" = 0 ] || fail "cosign_verify returned ${cv_rc} when cosign verified both the signature and the attestation, want 0"
# Both halves, `verify` AND `verify-attestation`, bind the signer to the version being installed.
want_id="--certificate-identity https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v0.8.3 "
[ "$(grep -c -- "${want_id}" "${dir}/c4-cosign-bin/argv")" = 2 ] \
  || fail "cosign_verify did not pass the exact identity of the requested tag to both verify and verify-attestation: $(cat "${dir}/c4-cosign-bin/argv")"
! grep -q 'regexp' "${dir}/c4-cosign-bin/argv" || fail "cosign_verify still passes an identity regexp to cosign"
( PATH="${dir}/c4-cosign-bin:${PATH}"; export PATH; cosign_verify ghcr.io/x/y:1 "" ) && cv_rc=0 || cv_rc=$?
[ "${cv_rc}" = 1 ] || fail "cosign_verify returned ${cv_rc} with no version to bind the signer to, want 1 (never a fallback to any tag)"
: > "${dir}/c4-cosign-bin/refuse"
( PATH="${dir}/c4-cosign-bin:${PATH}"; export PATH; cosign_verify ghcr.io/x/y:1 0.8.3 ) && cv_rc=0 || cv_rc=$?
[ "${cv_rc}" = 1 ] || fail "cosign_verify returned ${cv_rc} when cosign REFUSED the image, want 1 — a refusal that reads as success is worse than no check"

# ...and the claim itself is inside the branch that check gates.
claim_line="$(grep -n 'cosign-signed, SBOM-attested' "${UP_SH}" | head -1 | cut -d: -f1 || true)"
[ -n "${claim_line}" ] || fail "the 'cosign-signed, SBOM-attested' claim is gone from scripts/up.sh — if it was reworded rather than made true, this guard is now pointing at nothing"
guard_line="$(grep -n '^    if \$verified_all; then' "${UP_SH}" | head -1 | cut -d: -f1 || true)"
[ -n "${guard_line}" ] && [ "${guard_line}" -lt "${claim_line}" ] \
  || fail "scripts/up.sh prints 'cosign-signed, SBOM-attested' outside the \$verified_all branch — the claim is made again on boxes where cosign never ran (F005/F100)"
# The pull loop checks and uses the digest that was pulled, not the tag again, and binds the signer to the version.
eval "$(sed -n '/^pulled_verify() {/,/^}/p' "${UP_SH}")"
pull_block="$(sed -n '/^  pulled_all=false$/,/^  if \$pulled_all; then$/p' "${UP_SH}" | sed '$d')"
[ -n "${pull_block}" ] || fail "could not extract up.sh's pull-first block"
pull_run() { # DIGESTS GOOD: docker reports DIGESTS for each pulled image; cosign verifies only the digest GOOD
  ( digests="$1" good="$2"; calls="${dir}/c4-calls"; : > "${calls}"
    command() { if [ "$*" = "-v cosign" ]; then [ "${good}" != no-cosign ]; else builtin command "$@"; fi; }
    log() { :; }; warn() { :; }
    docker() {
      echo "docker $*" >> "${calls}"
      [ "$1 $2" != "image inspect" ] || for d in ${digests}; do echo "${5%:*}@sha256:${d}"; done
    }
    cosign_verify() { echo "cosign $1 $2" >> "${calls}"; case "$1" in *"@sha256:${good}") ;; *) return 1 ;; esac; }
    eval "${pull_block}"
    echo "${pulled_all} ${verified_all}" )
}
c4_ver="$(grep -oE 'Version = "[^"]+"' "${REPO_ROOT}/internal/version/version.go" | head -1 | cut -d'"' -f2)"
[ "$(pull_run "aa bb" bb)" = "true true" ] || fail "up.sh refused an image one of whose digests cosign verified"
grep -qx "cosign ghcr.io/cjohnstoniv/wardynd@sha256:bb ${c4_ver}" "${dir}/c4-calls" \
  || fail "up.sh does not verify the pulled digest at the version being installed: $(cat "${dir}/c4-calls")"
grep -qx "docker tag ghcr.io/cjohnstoniv/wardynd@sha256:bb wardyn/wardynd:local" "${dir}/c4-calls" \
  || fail "up.sh runs another reference than the one cosign verified: $(grep 'docker tag' "${dir}/c4-calls")"
[ "$(pull_run "aa" bb)" = "false true" ] || fail "up.sh used an image cosign did not verify"
[ "$(pull_run "" bb)" = "false true" ] || fail "up.sh used an image whose digest it could not name to cosign"
! grep -q 'docker tag' "${dir}/c4-calls" || fail "up.sh tagged an unverified image: $(cat "${dir}/c4-calls")"
[ "$(pull_run "aa" no-cosign)" = "true false" ] || fail "with no cosign up.sh must keep the pulled images and drop the claim"
pass "C4 up.sh verifies with cosign (identity + CycloneDX attestation) before it claims the images are signed"

# ── C5: "Skipped the local build" means the pulled images are the ones used ──
# Moved here from scripts/test-claims-match-code.sh (#209 lane 2a) — it reads
# two lists straight out of up.sh's own source, which is extraction/derivation
# rather than a prose grep.
#
# The pull-first block fetched five published images and retagged them to the
# :local names compose uses, then unconditionally rebuilt four of them a few
# hundred lines later — so only wardynd's build was actually skipped, and the
# proxy and agent images an operator was told came from a signed release were
# local compiles. Both lists are DERIVED from the script here; a hand-copied
# second copy is what drifted in the first place.
pulled_local="$(sed -n '/^      for pair in /,/; do$/p' "${UP_SH}" \
                | grep -oE '"[a-z0-9-]+:wardyn/[a-z0-9-]+:local"' \
                | sed -E 's/.*:(wardyn\/[a-z0-9-]+:local)"/\1/' | sort -u)"
[ -n "${pulled_local}" ] || fail "could not derive the pull-first image list from scripts/up.sh — the 'for pair in' loop changed shape and this guard would check nothing"

# What the run-components section builds WHEN the pull succeeded, derived from
# the `if $pulled_all` arm itself.
pulled_branch="$(awk '/^    if \$pulled_all; then$/{g=1;next} g&&/^    else$/{g=0} g' "${UP_SH}")"
[ -n "${pulled_branch}" ] || fail "scripts/up.sh's run-components section is not gated on \$pulled_all at all — every image the pull-first block fetched is rebuilt over on the next \`make setup\` (F099)"
built_when_pulled="$( { printf '%s\n' "${pulled_branch}" | grep -oE 'compose --profile build-only build [a-z0-9-]+' | awk '{print $NF}'
                        printf '%s\n' "${pulled_branch}" | sed -nE 's/^ *_svcs="([a-z0-9 -]+)".*/\1/p' | tr ' ' '\n'; } | sort -u)"

COMPOSE_YAML="${REPO_ROOT}/deploy/compose/docker-compose.yaml"
svc_image() { awk -v s="  $1:" '$0==s{f=1;next} f&&/^  [a-z]/{f=0} f&&/^    image:/{print $2;exit}' "${COMPOSE_YAML}"; }
for svc in ${built_when_pulled}; do
  [ -n "${svc}" ] || continue
  img="$(svc_image "${svc}")"
  case "${img}" in \$\{*:-*\}) img="${img#*:-}"; img="${img%\}}" ;; esac
  printf '%s\n' "${pulled_local}" | grep -xF "${img}" >/dev/null \
    && fail "scripts/up.sh pulls ${img} and then rebuilds service '${svc}' anyway — the published image is discarded and 'Skipped the local build' is false for it (F099)"
done

# The counterweight: the NOT-pulled arm must still build every one of them, or
# this guard would be satisfied by simply building nothing.
notpulled_branch="$(awk '/^    if \$pulled_all; then$/{g=1;next} g==1&&/^    else$/{g=2;next} g==2&&/^    fi$/{g=0} g==2' "${UP_SH}")"
built_when_built="$( { printf '%s\n' "${notpulled_branch}" | grep -oE 'compose --profile build-only build [a-z0-9-]+' | awk '{print $NF}'
                       printf '%s\n' "${notpulled_branch}" | sed -nE 's/^ *_svcs="([a-z0-9 -]+)".*/\1/p' | tr ' ' '\n'; } | sort -u)"
for svc in proxy-image agent-base agent-claude-code agent-codex-cli agent-aws-sso; do
  printf '%s\n' "${built_when_built}" | grep -xF "${svc}" >/dev/null \
    || fail "with no published images to pull, scripts/up.sh no longer builds '${svc}' — the air-gapped / pre-push / WARDYN_BUILD_LOCAL path needs all five (F099)"
done
# ...and agent-claude-code is built on BOTH arms: Wardyn publishes no image
# carrying the vendor CLI, so there is nothing to pull for it (docs/VERIFY.md).
printf '%s\n' "${built_when_pulled}" | grep -xF agent-claude-code >/dev/null \
  || fail "the pulled arm skips agent-claude-code, which is never published — the one agent that MUST be built locally would be missing after \`make setup\` (F099)"
pass "C5 no service whose image the pull-first block retags is rebuilt unconditionally"

echo "test-up-probes: self-test PASS"
