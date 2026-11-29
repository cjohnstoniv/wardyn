#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Seeded test backend for the Playwright UI e2e suite (task #8).
#
# Boots a fast, hermetic control plane — real wardynd + real Postgres + the `none`
# runner (no agent containers) — serving the BUILT embedded UI (ui/dist-e2e), seeded
# with deterministic fixtures via the public API + a per-up admin token. This is
# the default Playwright gate target (NOT the full docker-compose stack), so PR
# runs are fast and reproducible. The nightly job runs Playwright against the
# real compose stack instead (see .github/workflows/nightly.yml).
#
# Usage:
#   scripts/e2e-backend.sh up       # build, migrate, seed, serve (foreground-ish: writes a PID file)
#   scripts/e2e-backend.sh down     # stop wardynd, drop the e2e DB contents
#   scripts/e2e-backend.sh seed     # (re)seed fixtures into a running backend
#   scripts/e2e-backend.sh wait     # block until /healthz is ready
#   scripts/e2e-backend.sh token    # print this instance's token for a test client
#
# Env (this file's own reads only — WARDYN_E2E_PG_HOSTPORT and the rest of
# docs/ENV.md's Test/internal-only e2e table are wrapper knobs run-ui-e2e.sh /
# screenshots.sh convert INTO WARDYN_E2E_DSN before this script ever runs;
# F063):
#   WARDYN_E2E_DSN           Postgres DSN     (default: dockerized wardyn-test-pg :55432/wardyn_e2e)
#   WARDYN_E2E_TOKEN         admin bearer token (default: mint a fresh one per `up`)
#   WARDYN_E2E_ADDR          listen address   (default: 127.0.0.1:8088)
#   WARDYN_E2E_UI_ADDR       UI-sandbox gateway listen address (default: 127.0.0.1:8089) — must differ from WARDYN_E2E_ADDR
#   WARDYN_E2E_INTERNAL_ADDR proxy-facing internal TLS listen address (default: 127.0.0.1:8443) — wardynd binds
#                            this whenever -control-plane-url is https (the default), regardless of
#                            ADDR/UI_ADDR; a caller running more than one instance on one host (the
#                            per-screen fanout, run-ui-e2e.sh's lanes) must give each its own
#   WARDYN_E2E_PG_CONTAINER  psql container   (default: wardyn-test-pg) — used for SQL state seeding
#   WARDYN_E2E_PG_DBNAME     e2e database name (default: wardyn_e2e)
#   WARDYN_E2E_AGE_KEY       pinned age identity (default: unset, mint a fresh one per `up`)
#   WARDYN_E2E_SKIP_BUILD    1 reuses the built .e2e-bin/wardynd instead of rebuilding it
#   WARDYN_E2E_NO_UI_BUILD   1 reuses the existing ui/dist-e2e instead of rebuilding it
#   WARDYN_E2E_BASE_PATH     serve under this WARDYN_BASE_PATH (e.g. /wardyn) behind test/basepathproxy
#   WARDYN_E2E_PROXY_ADDR    that proxy's listen address (default: 127.0.0.1:8090); only with WARDYN_E2E_BASE_PATH
#   WARDYN_E2E_TMUX_BUILD    1 also builds .e2e-bin/wardynd-tmux (-tags e2etmux: the test-only local-tmux runner)
#   WARDYN_E2E_TMUX          1 serves that binary with -runner docker, so the production attach endpoint
#                            drives a REAL tmux (throwaway socket, deploy/images/common/tmux.conf) and the
#                            seeded RUNNING fixture is attachable. A missing tmux or binary fails `up`; it never skips
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"
WARDYN_LOG_TAG="[e2e]"
source "${REPO_ROOT}/scripts/lib/common.sh"
source "${REPO_ROOT}/scripts/lib/e2e-network.sh"

# Provision + exec wardyn-test-pg on the same daemon as up.sh pg (dual-daemon boxes).
wardyn_pick_docker_host

DSN="${WARDYN_E2E_DSN:-postgres://wardyn:wardyn@localhost:55432/wardyn_e2e?sslmode=disable}"
TOKEN="${WARDYN_E2E_TOKEN:-}"
ADDR="$(e2e_listen_addr "${WARDYN_E2E_ADDR:-127.0.0.1:8088}")"
# Age identity for wardynd's secret store. MINTED PER `up` (cmd_up, via
# `wardynd -gen-age-key` — the same mint scripts/up.sh + scripts/setup.sh use)
# rather than hard-coded: a committed key is published the moment it is pushed,
# and wardynd fail-closed refuses publicly-known keys (knownPublicAgeKeys in
# cmd/wardynd/main.go). A fresh key per boot is safe here precisely because
# cmd_up also resets the schema, so no ciphertext outlives the key it was
# written under — the boot-key fail-closed path is never hit.
# Override to pin your own (e.g. to keep a hand-seeded DB readable).
AGE_KEY="${WARDYN_E2E_AGE_KEY:-}"
# The UI-sandbox gateway's SECOND listener (docs/UI-SANDBOXES.md). On by
# default here so ui-sandbox.spec.ts drives the run-detail lane's real
# enabled states against a real /healthz instead of a stubbed one; it must
# differ from ADDR or wardynd refuses to boot. The per-screen fanout gives
# each instance its own ports, so override this alongside WARDYN_E2E_ADDR.
UI_ADDR="$(e2e_listen_addr "${WARDYN_E2E_UI_ADDR:-127.0.0.1:8089}")"
# wardynd's proxy-facing internal TLS listener (-internal-listen /
# WARDYN_INTERNAL_LISTEN, cmd/wardynd/boot_flags.go): it runs whenever
# -control-plane-url is https, which is the daemon's own default, so it binds
# unconditionally regardless of ADDR/UI_ADDR. Give it the same per-instance
# override ADDR/UI_ADDR already get, or two isolated instances on one host
# (the per-screen fanout, run-ui-e2e.sh's lanes) both fight over the fixed
# :8443 default and the second one's `up` dies on the bind.
INTERNAL_ADDR="$(e2e_listen_addr "${WARDYN_E2E_INTERNAL_ADDR:-127.0.0.1:8443}")"
PG_CONTAINER="${WARDYN_E2E_PG_CONTAINER:-wardyn-test-pg}"
PG_DBNAME="${WARDYN_E2E_PG_DBNAME:-wardyn_e2e}"
BASE_URL="$(e2e_base_url "${ADDR}")"
# Base-path mode (#1154): wardynd serves under WARDYN_BASE_PATH, so every call
# this script makes to it carries the prefix, and test/basepathproxy fronts it
# the way an operator's reverse proxy would. Empty = the default, unchanged.
BASE_PATH="${WARDYN_E2E_BASE_PATH:-}"
PROXY_ADDR="$(e2e_listen_addr "${WARDYN_E2E_PROXY_ADDR:-127.0.0.1:8090}")"
DAEMON_URL="${BASE_URL}${BASE_PATH}"
BIN_DIR="${REPO_ROOT}/.e2e-bin"
# PID/log keyed by listen port so multiple isolated instances (the per-screen e2e
# fanout: own port + own DB each) never kill or clobber each other.
_PORT="${ADDR##*:}"
PID_FILE="${BIN_DIR}/wardynd-${_PORT}.pid"
LOG_FILE="${BIN_DIR}/wardynd-${_PORT}.log"
PROXY_PID_FILE="${BIN_DIR}/basepathproxy-${_PORT}.pid"
PROXY_LOG_FILE="${BIN_DIR}/basepathproxy-${_PORT}.log"
TMUX_SOCK_FILE="${BIN_DIR}/tmux-${_PORT}.sock"
TOKEN_FILE="${BIN_DIR}/token-${_PORT}"

# log() uses WARDYN_LOG_TAG="[e2e]" set before sourcing common.sh above.
die()  { printf '\033[1;31m[e2e:err]\033[0m %s\n' "$*" >&2; exit 1; }

# psql helper against the seeding container.
psql_e2e() { docker exec -i "${PG_CONTAINER}" psql -U wardyn -d "${PG_DBNAME}" "$@"; }

api() {  # api METHOD PATH [JSON_BODY]
  local method="$1" path="$2" body="${3:-}"
  if [[ -n "${body}" ]]; then
    curl -fsS -X "${method}" -H "Authorization: Bearer ${TOKEN}" \
      -H 'Content-Type: application/json' -d "${body}" "${DAEMON_URL}${path}"
  else
    curl -fsS -X "${method}" -H "Authorization: Bearer ${TOKEN}" "${DAEMON_URL}${path}"
  fi
}

cmd_build() {
  # Skip when the binaries are already built (the per-screen fanout pre-builds
  # once, then each isolated instance reuses .e2e-bin to avoid racing on the
  # shared output path).
  if [[ "${WARDYN_E2E_SKIP_BUILD:-0}" == "1" && -x "${BIN_DIR}/wardynd" ]]; then
    log "Reusing pre-built ${BIN_DIR}/wardynd (WARDYN_E2E_SKIP_BUILD=1)"
    return 0
  fi
  log "Building wardynd (none runner; no -tags docker needed) + wardyn CLI"
  go build -o "${BIN_DIR}/wardynd" ./cmd/wardynd
  go build -o "${BIN_DIR}/wardyn"  ./cmd/wardyn
  if [[ "${WARDYN_E2E_TMUX_BUILD:-0}" == "1" ]]; then
    log "Building wardynd-tmux (-tags e2etmux: test-only local-tmux runner)"
    go build -tags e2etmux -o "${BIN_DIR}/wardynd-tmux" ./cmd/wardynd
  fi
  if [[ -n "${BASE_PATH}" ]]; then
    go build -o "${BIN_DIR}/basepathproxy" ./test/basepathproxy
  fi
  # Always rebuild the UI bundle on a non-skip build so the served app reflects
  # the current ui/src (reusing a stale ui/dist-e2e silently serves old UI — a real
  # footgun when iterating on the composer). Set WARDYN_E2E_NO_UI_BUILD=1 to reuse
  # an existing dist deliberately.
  if [[ "${WARDYN_E2E_NO_UI_BUILD:-0}" == "1" && -d "${REPO_ROOT}/ui/dist-e2e" ]]; then
    # Guard (X2-F17): WARDYN_E2E_NO_UI_BUILD=1 skips the rebuild unconditionally,
    # so a dist built before the last edit to anything Vite actually reads is
    # served silently — exactly the footgun the comment above names. Refuse
    # when any file under ui/ (besides dist/, node_modules/, and Playwright's
    # own test-results/) is newer than ui/dist-e2e itself: Vite's real inputs are
    # not just ui/src — ui/index.html is the build ENTRY, and ui/public,
    # ui/package.json + pnpm-lock.yaml, ui/vite.config.ts, ui/tsconfig*.json
    # all change what a build produces. emptyOutDir (vite.config.ts) empties
    # then repopulates the dist directory on every real build, so its own
    # mtime is a build stamp.
    # ponytail: whole-tree mtime, not a content hash — a touch with no content
    # change false-positives; rebuild once (unset the knob) to clear it.
    stale_src="$(find "${REPO_ROOT}/ui" -path '*/node_modules' -prune -o -path '*/dist' -prune -o -path '*/dist-e2e' -prune \
      -o -path '*/test-results' -prune -o -type f -newer "${REPO_ROOT}/ui/dist-e2e" -print -quit)"
    if [[ -n "${stale_src}" ]]; then
      die "ui/dist-e2e is stale: ${stale_src#${REPO_ROOT}/} was modified after the last ui/dist-e2e build, but WARDYN_E2E_NO_UI_BUILD=1 is reusing it — unset WARDYN_E2E_NO_UI_BUILD or rebuild with 'cd ui && pnpm build --mode e2e --outDir dist-e2e'"
    fi
    log "Reusing existing ui/dist-e2e (WARDYN_E2E_NO_UI_BUILD=1)"
  else
    log "Building UI bundle (ui/dist-e2e)"
    ( cd ui && pnpm install --frozen-lockfile && pnpm build --mode e2e --outDir dist-e2e )
  fi
}

# cmd_wait [PID] — with PID (the wardynd `up` just started), a wardynd that exits fails at once, and an
# answer on its port counts only while it runs: another process may have taken a picked port first.
cmd_wait() {
  log "Waiting for ${DAEMON_URL}/healthz"
  local rc=0
  wait_healthy "${DAEMON_URL}" 60 0.5 "${1:-}" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    cat "${LOG_FILE}" 2>/dev/null | tail -30
    [[ ${rc} -ne 2 ]] || die "wardynd exited before it served ${ADDR} (a port taken first exits with \"address already in use\" above)"
    die "wardynd did not become healthy"
  fi
  log "wardynd healthy"
}

cmd_up() {
  if [[ "${WARDYN_E2E_TMUX:-0}" == "1" ]]; then
    e2e_require_loopback "${ADDR}" "${UI_ADDR}" "${INTERNAL_ADDR}"
    [[ -z "${BASE_PATH}" ]] || e2e_require_loopback "${PROXY_ADDR}"
  fi
  mkdir -p "${BIN_DIR}"
  # Parsed up front (not just "a few lines later") so BOTH fail-closed messages
  # below can report the port this run is actually configured for — F062: the
  # first die() used to hardcode ":55432" even when WARDYN_E2E_DSN pointed
  # elsewhere, telling an operator on a repointed lane to look at the wrong
  # port entirely.
  # -n ... p, NOT a bare s///: sed echoes its INPUT UNCHANGED when the pattern
  # does not match, so a DSN with no explicit port (postgres://host/db) used to
  # set dsn_port to the entire DSN — which printed a whole DSN where the die()
  # below promises a port, made the `<unknown ...>` fallback unreachable, and
  # tripped the mismatch check below into aborting a perfectly valid run.
  # Suppress-and-print makes a non-match yield the empty string instead.
  dsn_port="$(printf '%s' "${DSN}" | sed -nE 's#^[a-zA-Z]+://[^/]*:([0-9]+)/.*#\1#p')"
  if ! docker exec "${PG_CONTAINER}" pg_isready -U wardyn >/dev/null 2>&1; then
    if [[ "${PG_CONTAINER}" == "wardyn-test-pg" ]]; then
      log "Postgres container '${PG_CONTAINER}' not ready; self-provisioning via scripts/up.sh pg"
      "${REPO_ROOT}/scripts/up.sh" pg || die "scripts/up.sh pg failed to provision ${PG_CONTAINER}"
    else
      die "Postgres container '${PG_CONTAINER}' not ready on :${dsn_port:-<unknown — WARDYN_E2E_DSN did not parse>}. Start it (docker run ... postgres) on that port, or unset WARDYN_E2E_PG_CONTAINER to let 'scripts/up.sh pg' self-provision the default."
    fi
  fi
  # wardynd CONNECTS via DSN's host:port, but every seed/reset call below goes
  # through `docker exec ${PG_CONTAINER}` — a plain container exec, which is
  # blind to DSN and always reaches whatever THAT container serves on ITS OWN
  # published port. A caller who repoints DSN's port (WARDYN_E2E_DSN — the
  # variable this script actually reads; run-ui-e2e.sh's WARDYN_E2E_PG_HOSTPORT
  # and screenshots.sh's equivalent are wrapper-only knobs converted INTO a
  # DSN before this script ever sees them) without repointing PG_CONTAINER to
  # match would otherwise silently serve one database while seeding another.
  # Loud and early beats that silent split: fail closed rather than run a spec
  # suite against data it never actually seeded.
  container_port="$(docker port "${PG_CONTAINER}" 5432/tcp 2>/dev/null | head -1 | sed -E 's#.*:##')"
  if [[ -n "${dsn_port}" && -n "${container_port}" && "${dsn_port}" != "${container_port}" ]]; then
    die "DSN port ${dsn_port} != '${PG_CONTAINER}' published port ${container_port} — wardynd would SERVE ${dsn_port} while every seed/reset below hits ${container_port}. Point both at the same Postgres (set WARDYN_E2E_DSN to a DSN on port ${container_port}, or set WARDYN_E2E_PG_CONTAINER to the container actually listening on ${dsn_port})."
  fi
  # THE one place the e2e database gets created (callers used to each hand-copy
  # this line). up.sh pg only precreates the default wardyn_e2e, so a custom
  # WARDYN_E2E_PG_DBNAME — screenshots.sh's wardyn_shots, the per-screen fanout —
  # would otherwise never exist and wardynd would fail to connect. Idempotent:
  # "already exists" is the expected no-op on every run after the first.
  docker exec "${PG_CONTAINER}" psql -U wardyn -d wardyn -c "CREATE DATABASE \"${PG_DBNAME}\"" >/dev/null 2>&1 || true
  cmd_build
  # Mint the per-boot age identity (see AGE_KEY above). Must follow cmd_build:
  # it runs the binary we just built.
  if [[ -z "${AGE_KEY}" ]]; then
    AGE_KEY="$("${BIN_DIR}/wardynd" -gen-age-key | grep -E '^AGE-SECRET-KEY-' | head -1 || true)"
    [[ -n "${AGE_KEY}" ]] || die "wardynd -gen-age-key produced no key"
  fi
  cmd_down_quiet
  [[ -n "${TOKEN}" ]] || TOKEN="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
  local token_tmp
  token_tmp="$(mktemp "${TOKEN_FILE}.XXXXXX")"
  printf '%s\n' "${TOKEN}" > "${token_tmp}"
  mv -f "${token_tmp}" "${TOKEN_FILE}"
  # Fresh schema each up so seeded fixtures are deterministic (wardynd re-migrates
  # and re-stores its keys under this boot's AGE_KEY).
  log "Resetting ${PG_DBNAME} schema for deterministic fixtures"
  psql_e2e -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;" >/dev/null 2>&1 || true
  # WARDYN_RUNNER_TARGET: -runner none resolves the target "none", which no user
  # drive backend can name, so without it the API refuses EVERY drive with a 400
  # and the drives screen has nothing to exercise. Registration only — this
  # daemon still dispatches nothing.
  if [[ -n "${BASE_PATH}" ]]; then
    export WARDYN_BASE_PATH="${BASE_PATH}"
  fi
  local daemon_bin="${BIN_DIR}/wardynd" runner_sel=none
  if [[ "${WARDYN_E2E_TMUX:-0}" == "1" ]]; then
    command -v tmux >/dev/null 2>&1 || die "WARDYN_E2E_TMUX=1 needs a real tmux (>= 3.2) on PATH; the real-tmux specs fail without it, they never skip"
    [[ -x "${BIN_DIR}/wardynd-tmux" ]] || die "WARDYN_E2E_TMUX=1 needs ${BIN_DIR}/wardynd-tmux (build with WARDYN_E2E_TMUX_BUILD=1)"
    daemon_bin="${BIN_DIR}/wardynd-tmux" runner_sel=docker
    # A throwaway tmux server per backend, killed by cmd_down_quiet.
    export WARDYN_E2E_TMUX_SOCKET="wardyn-e2e-${_PORT}-${RANDOM}${RANDOM}"
    export WARDYN_E2E_TMUX_CONF="${WARDYN_E2E_TMUX_CONF:-${REPO_ROOT}/deploy/images/common/tmux.conf}"
    echo "${WARDYN_E2E_TMUX_SOCKET}" > "${TMUX_SOCK_FILE}"
  fi
  # The compose stack's Claude Code image: New Run refuses a harness no image
  # carries (harness_not_installed), and its default draft is Claude Code. Neither
  # runner here pulls it.
  local agent_images='{"claude-code":"wardyn/agent-claude-code:local"}'
  agent_images="${WARDYN_AGENT_IMAGES:-${agent_images}}"
  log "Starting wardynd (runner=${runner_sel}) on ${ADDR} → ${BASE_URL}, DB ${PG_DBNAME}"
  # Any exit before the backend is seeded (die, set -e, INT/TERM) stops the wardynd started below: a
  # failed `up` must never leave a backend holding the port. Cleared once `up` succeeds.
  trap 'exit 143' INT TERM HUP
  trap '_up_abort' EXIT
  # setsid: its own process group, so `down` stops it and anything it spawned together. 8>&- 9>&-: the
  # gate wrapper's lock fds (gate.sh) must not outlive the gate in this long-lived child.
  WARDYN_PG_DSN="${DSN}" WARDYN_ADMIN_TOKEN="${TOKEN}" WARDYN_AGE_KEY="${AGE_KEY}" \
    WARDYN_RUNNER_TARGET=docker WARDYN_AGENT_IMAGES="${agent_images}" \
    setsid "${daemon_bin}" \
      -runner "${runner_sel}" \
      -listen "${ADDR}" \
      -ui-sandbox-listen "${UI_ADDR}" \
      -ui-sandbox-advertise "$(e2e_base_url "${UI_ADDR}")" \
      -internal-listen "${INTERNAL_ADDR}" \
      -ui-dir "${REPO_ROOT}/ui/dist-e2e" \
      -default-policy "${REPO_ROOT}/examples/policies/demo.json" \
      >"${LOG_FILE}" 2>&1 8>&- 9>&- &
  echo $! > "${PID_FILE}"
  cmd_wait "$(cat "${PID_FILE}")"
  if [[ -n "${BASE_PATH}" ]]; then
    "${BIN_DIR}/basepathproxy" -listen "${PROXY_ADDR}" -target "${BASE_URL}" -prefix "${BASE_PATH}" \
      >"${PROXY_LOG_FILE}" 2>&1 &
    echo $! > "${PROXY_PID_FILE}"
    log "Waiting for the base-path proxy on ${PROXY_ADDR}"
    local prc=0
    wait_healthy "$(e2e_base_url "${PROXY_ADDR}")${BASE_PATH}" 40 0.25 "$(cat "${PROXY_PID_FILE}")" || prc=$?
    [[ ${prc} -ne 2 ]] || die "basepathproxy exited before it served ${PROXY_ADDR} (log: ${PROXY_LOG_FILE})"
    [[ ${prc} -eq 0 ]] || die "basepathproxy did not answer (log: ${PROXY_LOG_FILE})"
  fi
  cmd_seed
  # Another process on ${ADDR} answers the health check while wardynd is still starting. A wardynd that has
  # exited on its bind error by now is caught here; one that has not is not, and what stops the seed
  # above against another process is that process refusing the seed's calls (another wardynd refuses
  # this up's token). The same holds for the base-path proxy on ${PROXY_ADDR}.
  kill -0 "$(cat "${PID_FILE}")" 2>/dev/null || die "wardynd exited during up; whatever answered on ${ADDR} was not it"
  [[ -z "${BASE_PATH}" ]] || kill -0 "$(cat "${PROXY_PID_FILE}")" 2>/dev/null || die "basepathproxy exited during up; whatever answered on ${PROXY_ADDR} was not it (log: ${PROXY_LOG_FILE})"
  log "Seeded backend ready:"
  log "  URL:   ${DAEMON_URL}"
  if [[ -n "${BASE_PATH}" ]]; then
    log "  proxy: $(e2e_base_url "${PROXY_ADDR}")${BASE_PATH}/"
  fi
  log "  logs:  ${LOG_FILE}"
  trap - EXIT INT TERM HUP
}

# EXIT trap of a running `up` (cleared on success): stop what this run started.
_up_abort() {
  local rc=$?
  trap - EXIT
  cmd_down_quiet || true
  exit "${rc}"
}

cmd_down_quiet() {
  rm -f "${TOKEN_FILE}"
  if [[ -f "${TMUX_SOCK_FILE}" ]]; then
    tmux -L "$(cat "${TMUX_SOCK_FILE}")" kill-server >/dev/null 2>&1 || true
    rm -f "${TMUX_SOCK_FILE}"
  fi
  if [[ -f "${PROXY_PID_FILE}" ]]; then
    kill "$(cat "${PROXY_PID_FILE}")" >/dev/null 2>&1 || true
    rm -f "${PROXY_PID_FILE}"
  fi
  [[ -f "${PID_FILE}" ]] || return 0
  local pid; pid="$(cat "${PID_FILE}")"
  rm -f "${PID_FILE}"
  kill -0 "${pid}" 2>/dev/null || return 0
  # A stale pid file may now name an unrelated process (the number was recycled): TERM/KILL only a
  # process whose command line names this e2e wardynd, otherwise just drop the file (done above).
  local cmd
  cmd="$(tr '\0' ' ' < "/proc/${pid}/cmdline" 2>/dev/null || ps -p "${pid}" -o args= 2>/dev/null || true)"
  [[ "${cmd}" == *"${BIN_DIR}/wardynd"* ]] || { log "pid file ${PID_FILE##*/} names pid ${pid}, which is not this e2e wardynd; not signalling it"; return 0; }

  # Stop ONLY the process this script itself started and tracked in
  # PID_FILE — never a port-based kill (no `fuser -k`). A port-based kill can
  # hit an unrelated process that happens to be listening on the same number,
  # which on a shared box is someone else's session, not this run's backend.
  # `up` starts wardynd under setsid, so when it leads a group of its own (pgid == pid) the signal goes
  # to the whole group; a pid file from before that change signals the pid alone, never our own group.
  local target="${pid}" pgid
  pgid="$(ps -o pgid= -p "${pid}" 2>/dev/null | tr -d ' ' || true)"
  [[ "${pgid}" != "${pid}" ]] || target="-${pid}"
  kill -TERM -- "${target}" 2>/dev/null || true

  # WAIT for the process itself to exit, rather than guessing or polling the
  # port: run-ui-e2e.sh brings a fresh backend up per spec file on the SAME
  # port, so the next `up` would race a socket the TERM had not finished
  # releasing. Escalate to KILL after 10s, and fail loudly if even that has
  # not ended it 3s later.
  local waited=0
  while kill -0 "${pid}" 2>/dev/null; do
    if [[ ${waited} -eq 100 ]]; then
      log "wardynd pid ${pid} did not exit 10s after TERM; sending KILL"
      kill -KILL -- "${target}" 2>/dev/null || true
    elif [[ ${waited} -ge 130 ]]; then
      die "wardynd pid ${pid} is still running 3s after KILL; the next up would race its port"
    fi
    sleep 0.1
    waited=$((waited + 1))
  done
}

cmd_down() {
  log "Stopping wardynd + clearing ${PG_DBNAME}"
  cmd_down_quiet
  psql_e2e -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;" >/dev/null 2>&1 || true
}

cmd_token() {
  [[ -s "${TOKEN_FILE}" ]] || die "no token for ${ADDR}; start this instance with up first"
  cat "${TOKEN_FILE}"
}

# Deterministic fixtures. Created via the API (correct shapes), then diversified
# into every RunState / ApprovalState via SQL so the UI renders the full matrix —
# crucially COMPLETED, the state that previously crashed the console.
cmd_seed() {
  TOKEN="$(cmd_token)"
  log "Seeding deterministic fixtures via API + SQL"
  # Match fixtures.ts's per-person derivation without passing the bearer to psql.
  local token_hashes member_hash security_hash security2_hash open_egress_hash unit_admin_hash
  token_hashes="$(printf '%s' "${TOKEN}" | python3 -c '
import hashlib, sys
admin = sys.stdin.read()
for principal in ("e2e-member", "e2e-security-admin", "e2e-security-admin-2", "e2e-open-egress", "e2e-unit-admin"):
    token = "wdn_" + hashlib.sha256(f"{admin}:{principal}".encode()).hexdigest()
    print(hashlib.sha256(token.encode()).hexdigest(), end=" ")
')"
  read -r member_hash security_hash security2_hash open_egress_hash unit_admin_hash <<< "${token_hashes}"
  psql_e2e -v ON_ERROR_STOP=1 -v member_hash="${member_hash}" \
    -v security_hash="${security_hash}" -v security2_hash="${security2_hash}" \
    -v open_egress_hash="${open_egress_hash}" -v unit_admin_hash="${unit_admin_hash}" >/dev/null <<'SQL'
INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256)
VALUES
  ('69800000-0000-4000-8000-000000000001', 'e2e-member', 'member@e2e.wardyn.invalid',
   'user', 'standard', '[]', false, 'e2e member',
   :'member_hash'),
  ('69800000-0000-4000-8000-000000000002', 'e2e-security-admin', 'security-admin@e2e.wardyn.invalid',
   'security_admin', 'standard', '[]', false, 'e2e security admin',
   :'security_hash'),
  -- The second human of the governance four-eyes spec: its own principal AND its own mailbox, since the
  -- server counts one mailbox as one human.
  ('69800000-0000-4000-8000-000000000003', 'e2e-security-admin-2', 'security-admin-2@e2e.wardyn.invalid',
   'security_admin', 'standard', '[]', false, 'e2e security admin 2',
   :'security2_hash'),
  -- A member whose ceiling a spec widens to allow all egress (your-walls.spec.ts); e2e-member keeps the
  -- narrowed default ceiling that member-demos-sweep.spec.ts relies on.
  ('69800000-0000-4000-8000-000000000004', 'e2e-open-egress', 'open-egress@e2e.wardyn.invalid',
   'user', 'standard', '[]', false, 'e2e open egress member',
   :'open_egress_hash'),
  -- A person a spec makes a unit admin (governance-unit-admin.spec.ts and the governance specs' unit-admin cases);
  -- e2e-member stays a plain user.
  ('69800000-0000-4000-8000-000000000005', 'e2e-unit-admin', 'unit-admin@e2e.wardyn.invalid',
   'user', 'standard', '[]', false, 'e2e unit admin',
   :'unit_admin_hash')
ON CONFLICT (id) DO NOTHING;
SQL
  # The fixture install is ONBOARDED. The suite's specs exercise the console,
  # not the first-run funnel (which has its own specs and mocks) — and this
  # backend deliberately runs with NO runner, whose permanent runner:fail would
  # otherwise hold every route behind the setup gate. This replaces the
  # localStorage seam three specs used to fake per-browser; the install-side
  # mark is the honest version of the same statement.
  api POST /api/v1/setup/onboarding-complete '' >/dev/null 2>&1 || true
  # A handful of runs (the none runner leaves them PENDING; we re-state below).
  # review C-02: index 4 (rn=5, fixed to COMPLETED below) is claude-code, not
  # codex-cli — codex-cli disables the "hold" tool-approvals option in the
  # wizard, which would clamp the audit-derived tool_approvals seeded below
  # right back to "auto" and defeat the fidelity this fixture exists to pin.
  local agents=(claude-code codex-cli claude-code claude-code claude-code claude-code claude-code claude-code claude-code)
  # #1197 L3: every fixture is untitled — that is the legacy/CLI/system-run
  # shape, and it must keep rendering by task (board-groups.ts's rowHeadline).
  # Fixtures 0 and 1 used to deliberately SHARE a title ("e2e group") to
  # exercise the old Runs board's title-GROUPING path (runs.tsx's
  # titleGroups) — #1197 D2 removed grouping-by-title from this page
  # entirely (it groups by need-then-time now), so that shared title has no
  # feature left to exercise, and every row here is addressed by its own task
  # text (openRuns and its per-row click tests, duplicated across
  # runs.spec.ts/runs-header.spec.ts/runs-detail.spec.ts/runs-cockpit.spec.ts,
  # all rely on it).
  local titles=("" "" "" "" "" "" "" "" "")
  for i in "${!agents[@]}"; do
    # review C-02: fixture 4 (rn=5, fixed to COMPLETED below) carries a
    # NON-DEFAULT audit-derived field (tool_approvals) on its own run.create
    # row, so runs-detail.spec.ts's clone tests can pin that a clone reads THAT row
    # (createRequestFromAudit) rather than just the run row, which carries no
    # tool_approvals at all. audit_events is append-only (a live trigger
    # refuses UPDATE/DELETE), so this has to ride the create body, not a
    # later patch.
    local extra=""
    [[ "${i}" == "4" ]] && extra=',"tool_approvals":"hold"'
    # U-08: no `|| true` here — a refused create used to renumber every
    # fixture after it (the fixture-number->state map below needs every fixture),
    # which broke runs/recording/audit specs with an unrelated-looking
    # failure instead of a loud seed error at the actual cause. `set -e`
    # (top of file) does the rest.
    api POST /api/v1/runs "{\"agent\":\"${agents[$i]}\",\"repo\":\"acme/widgets\",\"title\":\"${titles[$i]}\",\"task\":\"e2e fixture ${i}\"${extra}}" >/dev/null
  done
  # Diversify states deterministically by fixture number (fixture i gets row i+1 below) so specs can
  # target them. Not by created_at: two creates can land out of order, which moved fixture 1 off STARTING.
  # #1197 L3: a real terminal transition always stamps ended_at in the same
  # statement (migration 0092, store.go's UPDATE ... ended_at=CASE WHEN ...) —
  # this raw SQL bypasses that write path, so it stamps it here too. Without
  # it every terminal fixture (rn 5-9) carries ended_at=NULL, which the Runs
  # landing page's default 7-day ended_within window then reads as "outside
  # every window" (store_runs_filtered.go's ageWindowSQL: NULL comparisons
  # never satisfy >=) and drops silently instead of showing or counting as
  # hidden — a seed-script artifact a real backend can't produce (the store's
  # comment on killedVisibleSQL calls a NULL ended_at on a terminal row
  # "should not happen past migration 0092").
  psql_e2e >/dev/null <<'SQL' || true
WITH ordered AS (
  SELECT id, substring(task FROM '^e2e fixture ([0-9]+)$')::int + 1 AS rn
    FROM agent_runs WHERE task ~ '^e2e fixture [0-9]+$'
)
UPDATE agent_runs a SET state = v.state,
  ended_at = CASE WHEN v.state IN ('COMPLETED','STOPPED','FAILED','KILLED','ARCHIVED') THEN now() ELSE NULL END
FROM ordered o
JOIN (VALUES
  (1,'PENDING'),(2,'STARTING'),(3,'RUNNING'),(4,'WAITING_FOR_CONFIRMATION'),
  (5,'COMPLETED'),(6,'STOPPED'),(7,'FAILED'),(8,'KILLED'),(9,'ARCHIVED')
) AS v(rn,state) ON v.rn = o.rn
WHERE a.id = o.id;
SQL
  # A secret (metadata only; value never readable via API). Name must be
  # lowercase alphanumerics + . _ - ; body is {"value":"..."}.
  api PUT /api/v1/secrets/e2e-test-secret '{"value":"e2e-secret-value"}' >/dev/null 2>&1 || true
  # One onboarded workspace so the manual wizard's Basics step has something to
  # attach — the mount gate accepts onboarded sources ONLY, and it checks
  # membership (any status), so pending_scan is fine and the dir need not exist.
  # sources[]-shaped (the composition model, migration 0029) — NOT the legacy
  # kind/source scalar shape decodeWorkspaceRequest still folds for old callers;
  # this is what the API itself now returns for every workspace, and what the
  # UI's workspace-wizard/picker render against.
  api POST /api/v1/workspaces '{"name":"payments","sources":[{"type":"local_dir","path":"/home/me/projects/payments"}]}' >/dev/null 2>&1 || true
  # Run detail's UI-apps lane (docs/UI-SANDBOXES.md) reads ui_apps off the
  # run.policy.resolve envelope DISPATCH records (effectiveUIApps) — and the
  # `none` runner never dispatches, so the envelope goes in here exactly as
  # dispatch would write it. Attached to the RUNNING fixture rather than a new
  # run on purpose: the lane is owner-and-RUNNING-only, and the seeded run
  # count is load-bearing for other specs (runs, recording).
  # The real-tmux harness attaches to the RUNNING fixture, which needs a sandbox ref.
  if [[ "${WARDYN_E2E_TMUX:-0}" == "1" ]]; then
    psql_e2e -c "UPDATE agent_runs SET sandbox_ref = 'e2e-tmux' WHERE task = 'e2e fixture 2'" >/dev/null || die "could not give the RUNNING fixture a sandbox ref"
  fi
  psql_e2e >/dev/null 2>&1 <<'SQL' || true
SELECT audit_append(gen_random_uuid(), now(), id, 'system', 'wardynd', 'run.policy.resolve', id::text, 'success', '',
       '{"allowed_domains":[],"first_use_approval":"always_deny","min_confinement_class":"CC1","ui_apps":[{"name":"vscode","port":8080,"path":"/"}]}'::jsonb)
FROM agent_runs WHERE task = 'e2e fixture 2';
SQL
  # review R-03: fixture 6 (FAILED, rn=7 above) is runs-detail.spec.ts's "worst
  # realistic case" for the header's width trade — a bare seeded run under-
  # represented every sibling fact a REAL failed run carries alongside
  # failure_hint: no exit code, no workspace path, a short repo, nothing
  # pending. Keyed by task text ('e2e fixture 6'), a standalone block (not
  # the shared agents/titles loop above) so it cannot collide with another
  # lane's own edit to that loop.
  psql_e2e >/dev/null 2>&1 <<'SQL' || true
UPDATE agent_runs
   SET repo = 'github.com/acme-widgets/payments-platform-monorepo',
       workspace_path = '/home/agent/work/payments-platform-monorepo/services/billing'
 WHERE task = 'e2e fixture 6';
SELECT audit_append(gen_random_uuid(), now(), id, 'system', 'wardynd', 'run.complete', id::text, 'failure', '',
       '{"exit_code":137}'::jsonb)
FROM agent_runs WHERE task = 'e2e fixture 6';
-- review R-13/R-14: a PENDING approval was seeded here in the previous
-- round for width headroom, then dropped again — measuring the header's
-- real layout (review R-14's live inspection) found the row cannot fit
-- Kill on-screen at 1280px with it present AND still keep every one of
-- ConfinementChip/Interactive/the clone label/the task h1 at their own
-- floors, which are the things actually worth protecting. Per R-13's own
-- finding this combination (a TERMINAL run with a still-PENDING approval)
-- is not a reachable production state anyway — the kill/fail cascade
-- cancels a run's own pending approvals (runs_lifecycle.go) — so the
-- fixture is truer to production without it, not just narrower.
SQL
  log "Seed complete: $(psql_e2e -tAc 'SELECT count(*) FROM agent_runs') runs"
}

case "${1:-up}" in
  up)    cmd_up ;;
  down)  cmd_down ;;
  seed)  cmd_seed ;;
  wait)  cmd_wait ;;
  build) cmd_build ;;
  token) cmd_token ;;
  *) die "usage: $0 {up|down|seed|wait|build|token}" ;;
esac
