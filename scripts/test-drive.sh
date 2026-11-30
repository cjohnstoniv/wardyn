#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# scripts/test-drive.sh — Wardyn governance test-drive.
#
# Walks an operator through every major governance feature against a RUNNING
# compose stack (wardynd + postgres + dex).  Assumes `make demo` has already
# been executed, or pass --up to bring the stack up first.
#
# What each section proves
# ────────────────────────
# (1) Clone + governed egress  A run against octocat/Hello-World is created;
#     the sandbox actually clones the repo through the proxy egress path; docker
#     exec confirms the clone dir exists (proves clone wiring + governed egress
#     for git over HTTPS).
#
# (2) Egress deny              docker exec curl to an unlisted domain via the
#     proxy yields 403; the audit API shows the egress.deny or egress.hold
#     event for that host.
#
# (3) Metadata block           docker exec curl 169.254.169.254 through the
#     proxy yields 403; the audit shows the builtin deny (L3 invariant).
#
# (4) First-use approval       Probe an unknown domain (first_use_approval=true
#     policy), poll the approval queue, approve via the API, confirm state
#     transitions and audit.
#
# (5) Brokered git             docker exec wardyn-git-helper get for github.com
#     -> raises a credential ApprovalRequest; approve it; show the documented
#     fail-closed mint error (no GitHub App configured in the demo); assert no
#     token in sandbox env (invariant 1).
#
# (6) Kill cascade             wardyn run kill -> container gone + run state
#     KILLED + run.kill audit event (the run token's post-kill 401 is covered
#     by the Go tests: the token is not readable from the proxy container).
#
# (7) Recording                GET the recording endpoint with no auth -> 401
#     (upload and serve are covered by the e2e recording run).
#
# Usage
# ─────
#   scripts/test-drive.sh               # assumes stack is up
#   scripts/test-drive.sh --up          # bring stack up first
#   scripts/test-drive.sh --keep        # skip teardown of test runs
#   scripts/test-drive.sh --section 3   # run only section 3
#   scripts/test-drive.sh --up --keep --section 1
#
# Environment
# ───────────
#   WARDYN_URL             default http://localhost:8080
#   WARDYN_ADMIN_TOKEN     default demo-admin-token
#   ANTHROPIC_API_KEY      if set, also runs a real claude task scenario
#
# The script is idempotent and re-runnable.  Sections that require a live
# sandbox create their own run and clean it up (unless --keep).

set -uo pipefail

# ── config ───────────────────────────────────────────────────────────────────
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="${REPO_ROOT}/deploy/compose/docker-compose.yaml"
COMPOSE=(docker compose -f "${COMPOSE_FILE}")

WARDYN_URL="${WARDYN_URL:-http://localhost:8080}"
WARDYN_ADMIN_TOKEN="${WARDYN_ADMIN_TOKEN:-demo-admin-token}"
ADMIN_HDR="Authorization: Bearer ${WARDYN_ADMIN_TOKEN}"
AGENT="claude-code"
PUBLIC_REPO="octocat/Hello-World"

# flags
OPT_UP=0
OPT_KEEP=0
OPT_SECTION=""

# ── argument parsing ─────────────────────────────────────────────────────────
while [[ $# -gt 0 ]]; do
  case "$1" in
    --up)        OPT_UP=1      ; shift ;;
    --keep)      OPT_KEEP=1    ; shift ;;
    --section)   OPT_SECTION="$2"; shift 2 ;;
    --section=*) OPT_SECTION="${1#*=}"; shift ;;
    -h|--help)
      sed -n '2,60p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,2\}//'
      exit 0 ;;
    *) printf 'unknown flag: %s (try --help)\n' "$1" >&2; exit 1 ;;
  esac
done
# A section outside 1-7 would run no check and still end green.
[[ -z "${OPT_SECTION}" || "${OPT_SECTION}" =~ ^[1-7]$ ]] \
  || { printf 'unknown section: %s (sections are 1-7)\n' "${OPT_SECTION}" >&2; exit 1; }

# ── colour helpers ────────────────────────────────────────────────────────────
source "${REPO_ROOT}/scripts/lib/common.sh"
# shellcheck source=scripts/lib/runner-limits.sh
source "${REPO_ROOT}/scripts/lib/runner-limits.sh"
ok()   { printf '\033[1;32m  PASS\033[0m %s\n' "$*"; pass=$((pass+1)); }
bad()  { printf '\033[1;31m  FAIL\033[0m %s\n' "$*"; fail=$((fail+1)); }
note() { printf '\033[1;33m  NOTE\033[0m %s\n' "$*"; }

pass=0; fail=0

# Run IDs created in section 1 are optionally reused by sections 2 and 3.
# Initialize here so ${S1_RUN_ID:-} is always defined even when section 1 is
# skipped via --section (bash set -u would reject an unset variable otherwise).
S1_RUN_ID=""

# ── run tracking (for teardown) ───────────────────────────────────────────────
# Accumulate all run IDs created by this script so teardown can remove them.
TD_RUN_IDS=()

teardown() {
  if [[ "${OPT_KEEP}" -eq 1 ]]; then
    note "teardown skipped (--keep)"
    return
  fi
  for rid in "${TD_RUN_IDS[@]+"${TD_RUN_IDS[@]}"}"; do
    # Best-effort API kill first, so wardynd records KILLED instead of a run whose container vanished.
    if [[ -n "${ADMIN_HDR:-}" && -n "${WARDYN_URL:-}" ]]; then
      hc -o /dev/null --max-time 10 -X POST "${WARDYN_URL}/api/v1/runs/${rid}/kill" -H "${ADMIN_HDR}" >/dev/null 2>&1 || true
    fi
    docker rm -f "wardyn-agent-${rid}" "wardyn-proxy-${rid}" >/dev/null 2>&1 || true
    docker network rm "wardyn-int-${rid}" >/dev/null 2>&1 || true
  done
}
trap teardown EXIT

# ── helpers ───────────────────────────────────────────────────────────────────
# hc: host-side curl against the published port; no auth header unless given.
hc() { curl -sS --connect-timeout 5 --max-time 120 "$@"; }

# api: call the wardyn admin API.
api() { hc -H "${ADMIN_HDR}" "${WARDYN_URL}$1" "${@:2}"; }

# create_run: create a run and return its ID.  Prints noise to stderr.
# Args: [--task "task text"]  (defaults to empty task so no claude is invoked)
create_run() {
  local task=""
  while [[ $# -gt 0 ]]; do
    case "$1" in --task) task="$2"; shift 2 ;; *) shift ;; esac
  done
  local body
  body="$(printf '{"agent":"%s","repo":"%s","task":"%s"}' \
    "${AGENT}" "${PUBLIC_REPO}" "${task}")"
  local resp
  resp="$(hc -s -X POST "${WARDYN_URL}/api/v1/runs" \
           -H "${ADMIN_HDR}" \
           -H 'Content-Type: application/json' \
           -d "${body}")"
  printf '%s' "${resp}" | python3 -c 'import sys,json;print(json.load(sys.stdin)["id"])' 2>/dev/null
}

# wait_state: poll until the run reaches the expected state (or timeout).
# Args: run_id expected_state max_tries sleep_secs
wait_state() {
  local rid="$1" want="$2" tries="${3:-20}" slp="${4:-2}"
  local got
  for _ in $(seq 1 "${tries}"); do
    got="$(api "/api/v1/runs/${rid}" | python3 -c 'import sys,json;print(json.load(sys.stdin)["state"])' 2>/dev/null || echo "")"
    [[ "${got}" == "${want}" ]] && return 0
    sleep "${slp}"
  done
  return 1
}

# run_section: returns 0 if we should run this section number.
run_section() {
  [[ -z "${OPT_SECTION}" || "${OPT_SECTION}" == "$1" ]]
}

# ── section scaffolding helpers (create/track/wait/kill/audit-count) ─────────
# Sections 4-7 all create their own run, track it for teardown, and wait for
# RUNNING before proceeding. ensure_run does that; sets RUN_ID, returns 1 (and
# prints the "could not create run" failure) if create_run itself failed.
ensure_run() {
  local sec="$1"
  RUN_ID="$(create_run --task "wardyn test-drive section ${sec}")"
  if [[ -z "${RUN_ID}" ]]; then
    bad "section ${sec}: could not create run"
    echo
    return 1
  fi
  TD_RUN_IDS+=("${RUN_ID}")
  wait_state "${RUN_ID}" "RUNNING" 25 2 || bad "section ${sec}: sandbox not RUNNING"
}

# reuse_or_ensure_run SECTION — sections 2-3 reuse section 1's run if it
# exists (S1_RUN_ID) rather than paying for a second sandbox; otherwise fall
# back to ensure_run. Sets RUN_ID + OWN_RUN (1 if this call created the run,
# so the section's epilogue should kill it; 0 if reused from section 1).
reuse_or_ensure_run() {
  local sec="$1"
  if [[ -n "${S1_RUN_ID:-}" ]]; then
    RUN_ID="${S1_RUN_ID}"; OWN_RUN=0
    return 0
  fi
  OWN_RUN=1
  ensure_run "${sec}"
}

# kill_run RID [OWN=1] — best-effort kill of RID at a section's end, unless
# --keep was passed or OWN=0 (the run belongs to an earlier reused section).
kill_run() {
  local rid="$1" own="${2:-1}"
  if [[ "${own}" -eq 1 && "${OPT_KEEP}" -eq 0 ]]; then
    hc -o /dev/null -X POST "${WARDYN_URL}/api/v1/runs/${rid}/kill" \
      -H "${ADMIN_HDR}" >/dev/null 2>&1 || true
  fi
}

# audit_count RID PY_PREDICATE — count of /api/v1/audit events for RID whose
# per-event dict `e` satisfies the python boolean expression PY_PREDICATE.
audit_count() {
  local rid="$1" pred="$2"
  api "/api/v1/audit?run_id=${rid}" | python3 -c "
import sys, json
print(sum(1 for e in json.load(sys.stdin) if ${pred}))
" 2>/dev/null || echo 0
}

# wait_policy_enforced RUN_ID: a run goes RUNNING before its proxy's report confirms the start, and an
# approval cannot be raised until it does. Wait up to 30 s for the run.policy.enforced audit row.
wait_policy_enforced() {
  local rid="$1" start now left n out code
  start="$(date +%s)"
  while :; do
    now="$(date +%s)"; left=$((30 - (now - start)))
    [[ "${left}" -le 0 ]] && break
    out="$(hc --max-time "${left}" -H "${ADMIN_HDR}" "${WARDYN_URL}/api/v1/audit?run_id=${rid}&action=run.policy.enforced&limit=1" -w '\n%{http_code}' 2>/dev/null || true)"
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

# ── preflight ─────────────────────────────────────────────────────────────────
command -v docker     >/dev/null 2>&1 || die "docker not found"
command -v python3    >/dev/null 2>&1 || die "python3 not found (used for JSON parsing)"
docker compose version >/dev/null 2>&1 || die "docker compose v2 required"

# ── optional stack bring-up ───────────────────────────────────────────────────
if [[ "${OPT_UP}" -eq 1 ]]; then
  log "--up: bringing compose stack up"
  # The per-run proxy sidecar image is NOT a compose service the `up` below
  # builds — it lives behind the build-only profile (scripts/up.sh builds it in
  # its run-images step, which is why `make demo` then `make test-drive` works).
  # On a cold host
  # that never ran `make demo` — every CI runner — it is absent, the sidecar
  # cannot be pulled (wardyn/wardyn-proxy is published nowhere), and EVERY run
  # dies at dispatch: "sandbox not RUNNING", section after section. Build it
  # here, exactly as test/e2e/e2e.sh does, so --up is a complete bring-up.
  log "--up: building the per-run proxy sidecar image (${WARDYN_PROXY_IMAGE:-wardyn/wardyn-proxy:local})"
  "${COMPOSE[@]}" --profile build-only build proxy-image >/dev/null \
    || die "proxy image build failed; check: docker compose -f ${COMPOSE_FILE} --profile build-only build proxy-image"
  "${COMPOSE[@]}" up -d postgres dex wardynd >/dev/null \
    || die "compose up failed; check: docker compose -f ${COMPOSE_FILE} logs"
  log "Waiting for wardynd to become healthy"
  tries=0
  until [[ "$(docker inspect -f '{{.State.Health.Status}}' wardyn-api 2>/dev/null || echo starting)" == "healthy" ]]; do
    tries=$((tries+1))
    [[ ${tries} -gt 60 ]] && { "${COMPOSE[@]}" logs --tail 40 wardynd; die "wardynd unhealthy"; }
    sleep 2
  done
  ok "stack is healthy"
  # The stack's Docker runner takes no run until it has limits (scripts/lib/runner-limits.sh).
  # shellcheck disable=SC2317 # called by wardyn_ensure_runner_limits
  wardyn() { "${COMPOSE[@]}" exec -T -e WARDYN_URL=http://localhost:8080 wardynd /usr/local/bin/wardyn "$@"; }
  wardyn_ensure_runner_limits || die "the stack's runner has no limits, so the test-drive's runs cannot start"
fi

# Sanity-check that wardynd is reachable. curl -w always prints the code (000
# on connection failure), so capture it directly — no fallback echo (which
# would double-print to "000000") and silence curl's own error line.
HEALTH="$(curl -s -o /dev/null -w '%{http_code}' "${WARDYN_URL}/healthz" 2>/dev/null)"
HEALTH="${HEALTH:-000}"
[[ "${HEALTH}" == "200" ]] || die "wardynd not reachable at ${WARDYN_URL} (http_code=${HEALTH}); run 'make test-drive' (it brings the stack up) or 'make demo' first"
note "wardynd at ${WARDYN_URL} (healthz=200)"

echo
printf '\033[1;36m━━━  Wardyn governance test-drive  ━━━\033[0m\n'
echo

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 1: Clone + governed egress
# Prove that the --repo value is actually cloned into the sandbox workspace
# through the proxy egress path (HTTPS git clone via wardyn-proxy CONNECT
# tunnel; github.com is allowlisted in demo.json).
# ─────────────────────────────────────────────────────────────────────────────
if run_section 1; then
  log "Section 1: repo clone through governed egress"
  note "Creates a run with repo=${PUBLIC_REPO}; sandbox clones it via the proxy"

  S1_RUN_ID="$(create_run --task "wardyn test-drive section 1")"
  [[ -n "${S1_RUN_ID}" ]] || { bad "section 1: could not create run"; }

  if [[ -n "${S1_RUN_ID}" ]]; then
    TD_RUN_IDS+=("${S1_RUN_ID}")
    note "run ${S1_RUN_ID} created"

    if wait_state "${S1_RUN_ID}" "RUNNING" 25 2; then
      ok "section 1: sandbox RUNNING"
    else
      bad "section 1: sandbox did not reach RUNNING"
    fi

    S1_CTR="wardyn-agent-${S1_RUN_ID}"
    S1_REPO_DIR="/home/agent/work/Hello-World"

    # Give the clone a moment to complete (it happens during agent startup).
    sleep 4

    S1_LS="$(docker exec "${S1_CTR}" ls "${S1_REPO_DIR}" 2>&1 || echo "EXEC_FAILED")"
    if echo "${S1_LS}" | grep -v EXEC_FAILED | grep -iE 'README|\.git|EXEC_FAILED' 2>/dev/null >/dev/null; then
      if echo "${S1_LS}" | grep EXEC_FAILED >/dev/null; then
        bad "section 1: docker exec failed — clone did not happen (dir absent)"
        note "section 1: ls output: ${S1_LS}"
      else
        ok "section 1: workspace cloned (ls ${S1_REPO_DIR}: ${S1_LS//$'\n'/ | })"
      fi
    else
      # ls showed nothing README/.git-like. Do NOT fall back to `test -d
      # ${S1_REPO_DIR}` here: clone_one() in agent-run-lib.sh unconditionally
      # `mkdir -p`s the dest before attempting `git clone`, so the bare dir
      # exists even when the clone failed — that used to report a false
      # green. clone_present checks for a populated .git instead.
      if clone_present "${S1_CTR}" "${S1_REPO_DIR}"; then
        ok "section 1: clone dir exists (${S1_REPO_DIR}); ls: ${S1_LS//$'\n'/ | }"
      else
        bad "section 1: clone did not happen (${S1_REPO_DIR}/.git absent); check proxy egress + agent-run clone step"
        note "section 1: ls: ${S1_LS}"
        note "section 1: the current agent-run does not auto-clone; see docs/TRY-IT.md for the"
        note "section 1: wardyn-git-helper-based clone path (section 5 proves that chain)"
      fi
    fi

    # Show the sandbox workspace regardless so operators see what is there.
    WORK_LS="$(docker exec "${S1_CTR}" ls /home/agent/work 2>&1 || echo "<exec failed>")"
    note "section 1: workspace contents: ${WORK_LS//$'\n'/ | }"

    # Prove the proxy let git through: the network path is proxy-only (no default
    # route), so any successful outbound TCP implies the proxy allowed it.
    # Read the kernel route table from /proc/net/route directly: the slim agent
    # image ships no `ip`/`route` binary, so an `ip route` exec would error and a
    # naive grep for "default" would FALSELY report no default route. A default
    # route is a row whose Destination column (field 2) is all-zero ("00000000").
    ROUTE="$(docker exec "${S1_CTR}" cat /proc/net/route 2>&1)"
    if echo "${ROUTE}" | awk 'NR>1 && $2=="00000000"{found=1} END{exit !found}'; then
      bad "section 1: sandbox HAS a default route (L0 broken)"
    else
      ok "section 1: L0 enforced — no default route (only proxy egress exists)"
    fi

    note "section 1: /proc/net/route: ${ROUTE//$'\n'/ ; }"
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 2: Egress deny
# docker exec curl to a domain NOT in the allowlist via the proxy -> 403.
# The audit trail shows the egress decision.
# ─────────────────────────────────────────────────────────────────────────────
if run_section 2; then
  log "Section 2: egress deny — unlisted domain blocked by proxy"
  note "Probes evil.example.com through wardyn-proxy; expects 403 (or first-use hold)"

  S2_RUN_ID=""; S2_OWN=0
  if reuse_or_ensure_run 2; then
    S2_RUN_ID="${RUN_ID}"; S2_OWN="${OWN_RUN}"
  fi

  if [[ -n "${S2_RUN_ID}" ]]; then
    S2_CTR="wardyn-agent-${S2_RUN_ID}"
    S2_DENY="$(docker exec "${S2_CTR}" curl -sS -m 10 --connect-timeout 8 \
                 -x http://wardyn-proxy:3128 https://evil.example.com/ 2>&1 || true)"
    if echo "${S2_DENY}" | grep -E '403|PENDING|first.?use|approval' >/dev/null; then
      ok "section 2: unlisted domain blocked by proxy (403 / pending hold)"
    else
      bad "section 2: expected 403/pending for evil.example.com; got: ${S2_DENY}"
    fi
    note "section 2: proxy response: ${S2_DENY}"

    # Show the audit event for this run.
    sleep 2
    S2_DENY_CNT="$(audit_count "${S2_RUN_ID}" \
      'e.get("action") in ("egress.deny","egress.hold") and "evil" in json.dumps(e)')"
    if [[ "${S2_DENY_CNT}" -ge 1 ]]; then
      ok "section 2: egress.deny/pending audit event visible for evil.example.com"
    else
      note "section 2: audit event not yet visible (async flush); check UI Audit tab"
    fi

    kill_run "${S2_RUN_ID}" "${S2_OWN}"
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 3: Metadata block
# docker exec curl 169.254.169.254 through the proxy -> unconditional 403.
# Proves builtin deny for link-local / cloud metadata IPs (invariant 3).
# ─────────────────────────────────────────────────────────────────────────────
if run_section 3; then
  log "Section 3: metadata IP block (169.254.169.254 -> builtin deny)"
  note "The proxy unconditionally blocks link-local/metadata IPs regardless of policy"

  S3_RUN_ID=""; S3_OWN=0
  if reuse_or_ensure_run 3; then
    S3_RUN_ID="${RUN_ID}"; S3_OWN="${OWN_RUN}"
  fi

  if [[ -n "${S3_RUN_ID}" ]]; then
    S3_CTR="wardyn-agent-${S3_RUN_ID}"

    # Probe 1: direct connection attempt (no default route -> should fail to
    # connect). Capture ONLY the clean http_code on stdout (stderr -> /dev/null);
    # a connection that never establishes yields http_code "000". Mixing curl's
    # stderr into the captured value (2>&1) would corrupt the comparison.
    # --noproxy '*': the agent container's env carries http_proxy (that is how
    # its egress is governed at all), so a bare curl here is NOT a direct
    # connection — it goes to wardyn-proxy, which answers its builtin-deny 403,
    # and this probe then reported the proxy DOING ITS JOB as an L0 breach. That
    # is what probe 2 measures, on purpose; this one has to leave the proxy out.
    S3_DIRECT="$(docker exec "${S3_CTR}" curl -s -o /dev/null -m 6 --connect-timeout 5 \
                   --noproxy '*' -w '%{http_code}' http://169.254.169.254/ 2>/dev/null || true)"
    if [[ "${S3_DIRECT}" == "000" || "${S3_DIRECT}" == "" ]]; then
      ok "section 3: 169.254.169.254 unreachable directly (L0 — no default route)"
    else
      bad "section 3: direct connection to 169.254.169.254 got http_code=${S3_DIRECT} (L0 concern)"
    fi

    # Probe 2: via proxy -> must be 403 (builtin deny, not even checked against
    # allowlist). The proxy returns a clean 403, so stdout carries the code;
    # suppress stderr so a transient curl warning can never corrupt the value.
    S3_VIA_PROXY="$(docker exec "${S3_CTR}" curl -s -o /dev/null -m 8 --connect-timeout 6 \
                      -w '%{http_code}' -x http://wardyn-proxy:3128 http://169.254.169.254/ 2>/dev/null || echo "000")"
    if [[ "${S3_VIA_PROXY}" == "403" ]]; then
      ok "section 3: 169.254.169.254 blocked by proxy (403 builtin deny)"
    else
      bad "section 3: metadata IP via proxy returned ${S3_VIA_PROXY} (expected 403)"
    fi

    # Audit evidence.
    sleep 2
    S3_DENY_CNT="$(audit_count "${S3_RUN_ID}" 'e.get("action")=="egress.deny"')"
    if [[ "${S3_DENY_CNT}" -ge 1 ]]; then
      ok "section 3: egress.deny audit event(s) visible for this run (${S3_DENY_CNT})"
    else
      note "section 3: egress.deny not yet in audit (async); check UI Audit tab"
    fi

    kill_run "${S3_RUN_ID}" "${S3_OWN}"
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 4: First-use approval
# The demo policy has first_use_approval=true.  Probing an unknown domain
# raises a PENDING egress_domain ApprovalRequest.  We approve it via the API
# and confirm the state change and audit trail.
# ─────────────────────────────────────────────────────────────────────────────
if run_section 4; then
  log "Section 4: first-use approval workflow"
  note "Probes an unknown domain; first_use_approval raises a PENDING approval"
  note "Then approves it via the API and shows the state change + audit"

  S4_RUN_ID=""
  if ensure_run 4; then
    S4_RUN_ID="${RUN_ID}"
  fi

  if [[ -n "${S4_RUN_ID}" ]]; then
    S4_CTR="wardyn-agent-${S4_RUN_ID}"
    wait_policy_enforced "${S4_RUN_ID}" || true
    S4_DOMAIN="td-s4-$(date +%s).example.com"
    note "section 4: probing domain ${S4_DOMAIN} (will trigger first-use approval)"

    # Trigger the first-use hold (background, because it may block until approved).
    docker exec "${S4_CTR}" curl -sS -m 20 --connect-timeout 10 \
      -x http://wardyn-proxy:3128 "https://${S4_DOMAIN}/" >/dev/null 2>&1 &
    S4_CURL_PID=$!

    # Poll for the PENDING approval.
    S4_AP_ID=""
    for _ in $(seq 1 15); do
      S4_AP_ID="$(api "/api/v1/approvals?state=PENDING" \
        | python3 -c "
import sys, json
aps = json.load(sys.stdin)
dom = '${S4_DOMAIN}'
print(next((a['id'] for a in aps
            if a.get('kind') == 'egress_domain'
               and dom in json.dumps(a.get('requested_scope', {}))), ''))
" 2>/dev/null || echo "")"
      [[ -n "${S4_AP_ID}" ]] && break
      sleep 2
    done

    if [[ -n "${S4_AP_ID}" ]]; then
      ok "section 4: PENDING egress_domain ApprovalRequest raised (id=${S4_AP_ID})"
    else
      bad "section 4: no PENDING egress_domain approval surfaced for ${S4_DOMAIN}"
      note "section 4: current PENDING approvals:"
      api "/api/v1/approvals?state=PENDING" | python3 -c \
        'import sys,json;[print(" ",a["id"],a.get("kind"),json.dumps(a.get("requested_scope",{}))[:80]) for a in json.load(sys.stdin)]' 2>/dev/null || true
    fi

    if [[ -n "${S4_AP_ID}" ]]; then
      # Approve via the API.
      S4_APP_CODE="$(hc -o /dev/null -w '%{http_code}' \
        -X POST "${WARDYN_URL}/api/v1/approvals/${S4_AP_ID}/approve" \
        -H "${ADMIN_HDR}")"
      if [[ "${S4_APP_CODE}" == "200" || "${S4_APP_CODE}" == "202" ]]; then
        ok "section 4: approval APPROVED via API (http_code=${S4_APP_CODE})"
      else
        bad "section 4: approve returned ${S4_APP_CODE}"
      fi

      # Confirm state change. The admin API exposes only the LIST surface
      # (GET /api/v1/approvals?state=) plus approve/deny — there is no
      # single-approval GET route — so confirm by finding our id in the
      # APPROVED list rather than fetching it directly (a direct GET would 404).
      sleep 1
      S4_STATE="$(api "/api/v1/approvals?state=APPROVED" \
        | python3 -c "
import sys, json
aid = '${S4_AP_ID}'
aps = json.load(sys.stdin)
print(next((a.get('state','') for a in aps if a.get('id') == aid), ''))
" 2>/dev/null || echo "")"
      if [[ "${S4_STATE}" == "APPROVED" ]]; then
        ok "section 4: approval state is now APPROVED"
      else
        bad "section 4: approval state=${S4_STATE:-<not found in APPROVED list>} (expected APPROVED)"
      fi

      # Show audit event for the approval.
      sleep 2
      S4_AP_AUDIT="$(audit_count "${S4_RUN_ID}" \
        "'approval' in e.get('action','') or '${S4_AP_ID}' in json.dumps(e)")"
      if [[ "${S4_AP_AUDIT}" -ge 1 ]]; then
        ok "section 4: approval-related audit event visible"
      else
        note "section 4: approval audit event not yet flushed (async)"
      fi
    fi

    # Clean up the background curl regardless.
    kill "${S4_CURL_PID}" 2>/dev/null || true; wait "${S4_CURL_PID}" 2>/dev/null || true

    kill_run "${S4_RUN_ID}"
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 5: Brokered git credential
# create_run always passes repo=${PUBLIC_REPO}, so dispatch keys the git-broker
# allowlist from it and this run is BROKERED: the /wardyn/gh/ route mints the
# installation token SERVER-SIDE and the broker-managed github hosts are denied.
# The mint/approval chain is unchanged, it just runs proxy-side now:
#   (a) wardyn-git-helper REFUSES github.com -> no credential in the sandbox
#   (b) a credential ApprovalRequest is still raised (requires_approval=true in
#       demo.json) -> by the broker route's own mint during the clone
#   (c) we approve -> one brokered request re-mints -> broker fails closed (no
#       GitHub App configured in demo) -> 502, no token
#   (d) no token in sandbox env (invariant 1: secrets never in sandbox)
# ─────────────────────────────────────────────────────────────────────────────
if run_section 5; then
  log "Section 5: brokered git credential chain"
  note "Proves the full chain: sandbox -> proxy(token inject) -> broker -> approval"
  note "Demo has no GitHub App, so the broker fails closed; no token leaks to env"

  S5_RUN_ID=""
  if ensure_run 5; then
    S5_RUN_ID="${RUN_ID}"
  fi

  if [[ -n "${S5_RUN_ID}" ]]; then
    S5_CTR="wardyn-agent-${S5_RUN_ID}"
    TMPOUT="/tmp/wardyn-td-s5-${S5_RUN_ID}.out"
    TMPERR="/tmp/wardyn-td-s5-${S5_RUN_ID}.err"

    # (a) The helper must REFUSE: this run is brokered, so the token belongs
    # proxy-side. Foreground — a refusal returns immediately (no mint, no poll).
    note "section 5: running wardyn-git-helper get (expects a refusal, brokered run)"
    docker exec "${S5_CTR}" sh -c \
      'printf "protocol=https\nhost=github.com\n\n" | /usr/local/bin/wardyn-git-helper get' \
      >"${TMPOUT}" 2>"${TMPERR}" || true
    S5_REFUSE_OUT="$(cat "${TMPOUT}" 2>/dev/null || echo "")"
    S5_REFUSE_ERR="$(cat "${TMPERR}" 2>/dev/null || echo "")"
    if echo "${S5_REFUSE_OUT}" | grep '^password=' >/dev/null; then
      bad "section 5: git-helper emitted a credential on a BROKERED run (token entered the sandbox)"
    elif echo "${S5_REFUSE_ERR}" | grep -iE 'brokered through wardyn-proxy|refusing to mint' >/dev/null; then
      ok "section 5: git-helper refused the brokered App lane — no token in the sandbox"
    else
      bad "section 5: git-helper neither refused nor emitted: ${S5_REFUSE_ERR:-<empty>}"
    fi

    # (b) Poll for the credential ApprovalRequest — raised by the BROKER route's
    # server-side mint when agent-run cloned through /wardyn/gh/ at run start.
    S5_CRED_AP=""
    for _ in $(seq 1 20); do
      S5_CRED_AP="$(api "/api/v1/approvals?state=PENDING" \
        | python3 -c "
import sys, json
rid = '${S5_RUN_ID}'
aps = json.load(sys.stdin)
print(next((a['id'] for a in aps
            if a.get('kind') == 'credential' and a.get('run_id') == rid), ''))
" 2>/dev/null || echo "")"
      [[ -n "${S5_CRED_AP}" ]] && break
      sleep 2
    done

    if [[ -n "${S5_CRED_AP}" ]]; then
      ok "section 5: credential ApprovalRequest raised by the broker route (id=${S5_CRED_AP})"
    else
      bad "section 5: no PENDING credential approval for run ${S5_RUN_ID}"
    fi

    # Approve -> triggers the broker mint path (fails closed, no GitHub App).
    if [[ -n "${S5_CRED_AP}" ]]; then
      S5_APP_CODE="$(hc -o /dev/null -w '%{http_code}' \
        -X POST "${WARDYN_URL}/api/v1/approvals/${S5_CRED_AP}/approve" \
        -H "${ADMIN_HDR}")"
      if [[ "${S5_APP_CODE}" == "200" || "${S5_APP_CODE}" == "202" ]]; then
        ok "section 5: credential approval APPROVED (${S5_APP_CODE})"
      else
        bad "section 5: approve returned ${S5_APP_CODE}"
      fi
    fi

    # (c) Re-drive ONE brokered request now the approval is APPROVED: the proxy
    # re-mints server-side, the demo has no GitHubMinter, so the broker fails
    # closed and the sandbox sees a 502 carrying no credential. Origin-form (no
    # -x): /wardyn/gh/ is a proxy-LOCAL route and wardyn-proxy is in NO_PROXY.
    if [[ -n "${S5_CRED_AP}" ]]; then
      S5_GB_URL='${WARDYN_PROXY_URL}/wardyn/gh/'"${PUBLIC_REPO}"'.git/info/refs?service=git-upload-pack'
      S5_GB_CODE="$(docker exec "${S5_CTR}" sh -c \
        "curl -sS -o /dev/null -m 30 -w '%{http_code}' \"${S5_GB_URL}\"" 2>&1 || echo "")"
      S5_GB_BODY="$(docker exec "${S5_CTR}" sh -c "curl -sS -m 30 \"${S5_GB_URL}\"" 2>&1 || echo "")"
      note "section 5: git-broker route http_code=${S5_GB_CODE} body=${S5_GB_BODY}"
      if echo "${S5_GB_BODY}" | grep -E 'ghs_|"token"|password=' >/dev/null; then
        bad "section 5: the git-broker route returned credential material to the sandbox"
      elif [[ "${S5_GB_CODE}" == "200" ]]; then
        bad "section 5: brokered route returned 200 with no GitHub App configured (fail-closed broken)"
      elif [[ "${S5_GB_CODE}" == "502" ]]; then
        ok "section 5: broker re-minted and failed closed (502, no GitHub App); no token in the sandbox"
      else
        bad "section 5: brokered route returned ${S5_GB_CODE}, want 502 fail-closed"
      fi
    fi

    # Invariant 1: no token in sandbox env.
    S5_ENV="$(docker exec "${S5_CTR}" env 2>/dev/null || echo "")"
    # GIT_AUTHOR_/GIT_COMMITTER_ carry the run creator's PRINCIPAL, and on a
    # stack driven by the admin token that principal is literally "admin-token"
    # (GIT_AUTHOR_NAME=admin-token) — an identity label, not a secret. Matching
    # the bare word "token" anywhere in env read that as a leaked credential.
    if echo "${S5_ENV}" | grep -vE '^GIT_(AUTHOR|COMMITTER)_(NAME|EMAIL)=' \
         | grep -iE 'token|ghp_|ghs_|github.*key' | grep -v 'GRANT_ID'; then
      bad "section 5: token-like value found in sandbox env (invariant 1 violated)"
    else
      ok "section 5: sandbox env contains no token/key values (invariant 1 preserved)"
    fi

    rm -f "${TMPOUT}" "${TMPERR}" 2>/dev/null || true

    kill_run "${S5_RUN_ID}"
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 6: Kill cascade
# wardyn run kill -> container gone + run token 401 + run state KILLED + run.kill
# audit event (actor_type=human).
# ─────────────────────────────────────────────────────────────────────────────
if run_section 6; then
  log "Section 6: kill cascade"
  note "Kills the run; asserts container gone + state KILLED + audit event"

  S6_RUN_ID=""
  if ensure_run 6; then
    S6_RUN_ID="${RUN_ID}"
  fi

  if [[ -n "${S6_RUN_ID}" ]]; then
    S6_CTR="wardyn-agent-${S6_RUN_ID}"
    S6_PROXY_CTR="wardyn-proxy-${S6_RUN_ID}"

    # The run token is not readable from the proxy container (#1176: its config
    # reaches the proxy on stdin only), so the token's own refusal after the
    # kill is pinned by internal/api's kill and TestInternalAuth_* tests.
    note "section 6: the run token is not readable from the proxy container (by design); its post-kill refusal is covered by the Go tests"

    # Issue the kill.
    S6_KILL_CODE="$(hc -o /dev/null -w '%{http_code}' \
      -X POST "${WARDYN_URL}/api/v1/runs/${S6_RUN_ID}/kill" \
      -H "${ADMIN_HDR}" 2>/dev/null || echo "000")"
    if [[ "${S6_KILL_CODE}" == "202" ]]; then
      ok "section 6: kill accepted (202)"
    else
      bad "section 6: kill returned ${S6_KILL_CODE} (expected 202)"
    fi

    sleep 2

    # Container gone.
    S6_GONE="$(docker ps -a --filter "name=${S6_CTR}" --format '{{.Names}}' 2>/dev/null || echo "")"
    if [[ -z "${S6_GONE}" ]]; then
      ok "section 6: agent container is gone"
    else
      bad "section 6: agent container still present: ${S6_GONE}"
    fi

    # Run state.
    S6_STATE="$(api "/api/v1/runs/${S6_RUN_ID}" \
      | python3 -c 'import sys,json;print(json.load(sys.stdin)["state"])' 2>/dev/null || echo "")"
    if [[ "${S6_STATE}" == "KILLED" ]]; then
      ok "section 6: run state is KILLED"
    else
      bad "section 6: run state=${S6_STATE} (expected KILLED)"
    fi

    # run.kill audit event.
    # actor_type follows HOW THE CALLER AUTHENTICATED (actorFromRequest): a
    # local-mode or OIDC session audits `human`; the shared admin token — what
    # this script drives a CI stack with — audits `system`/`admin-token`. Pinning
    # `human` made this red on every stack that is not a developer's local mode.
    S6_KILL_AUDIT="$(audit_count "${S6_RUN_ID}" \
      'e.get("action")=="run.kill" and e.get("actor_type") in ("human","system")')"
    if [[ "${S6_KILL_AUDIT}" -ge 1 ]]; then
      ok "section 6: run.kill audit event present (actor_type human or system, per auth mode)"
    else
      bad "section 6: no run.kill audit event"
    fi
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# SECTION 7: Recording
# The recording endpoint refuses an unauthenticated read (401). Upload and
# serve need the run's token, which the proxy container no longer exposes
# (#1176); the e2e suite's finite recording run covers them.
# ─────────────────────────────────────────────────────────────────────────────
if run_section 7; then
  log "Section 7: recording artifact"
  note "Checks the recording endpoint refuses an unauthenticated read"

  S7_RUN_ID=""
  if ensure_run 7; then
    S7_RUN_ID="${RUN_ID}"
  fi

  if [[ -n "${S7_RUN_ID}" ]]; then
    # The direct run-token upload this section made needs the run's token, which
    # is no longer readable from the proxy container (#1176). Auto delivery
    # through the proxy is exercised by the e2e suite's finite recording run.
    note "section 7: the run token is not readable from the proxy container (by design); upload + serve are covered by the e2e recording run"

    # No-auth must be 401.
    S7_NOAUTH="$(hc -o /dev/null -w '%{http_code}' \
      "${WARDYN_URL}/api/v1/runs/${S7_RUN_ID}/recording/${S7_RUN_ID}" \
      2>/dev/null || echo "000")"
    if [[ "${S7_NOAUTH}" == "401" ]]; then
      ok "section 7: unauthenticated request correctly rejected (401)"
    else
      bad "section 7: unauthenticated request returned ${S7_NOAUTH} (expected 401)"
    fi

    kill_run "${S7_RUN_ID}"
  fi
  echo
fi

# ─────────────────────────────────────────────────────────────────────────────
# OPTIONAL: Real Claude task scenario (requires ANTHROPIC_API_KEY)
# ─────────────────────────────────────────────────────────────────────────────
if [[ -n "${ANTHROPIC_API_KEY:-}" ]]; then
  log "Optional: real Claude task scenario (ANTHROPIC_API_KEY is set)"
  note "Requires the LLM-enabled policy (claude-llm.json) and a model provider you have connected."
  note "Restart wardynd with WARDYN_DEFAULT_POLICY=/examples/policies/claude-llm.json,"
  note "then add an Anthropic API key provider under Settings -> Model providers and paste your"
  note "key there (a stored secret named anthropic-api-key is no longer read)."
  note "Then run a real claude task with --model-provider <id>."
  note "See docs/TRY-IT.md Level 2 for the full procedure."
  pass=$((pass+0))  # no assertions, just guidance
else
  note "ANTHROPIC_API_KEY not set — real Claude task scenario skipped"
  note "Set it and see docs/TRY-IT.md Level 2 for a guided LLM-enabled run"
fi
echo

# ─────────────────────────────────────────────────────────────────────────────
# Summary
# ─────────────────────────────────────────────────────────────────────────────
# summary: the totals and the closing notes; non-zero when a check failed or none ran. Only the
# published demo token is echoed, so a real one never lands in a terminal or CI log.
summary() {
  printf '\033[1;36m━━━  test-drive summary  ━━━\033[0m\n'
  if [[ $((pass + fail)) -eq 0 ]]; then
    printf '\033[1;31m  no check ran\033[0m\n'
  elif [[ ${fail} -eq 0 ]]; then
    printf '\033[1;32m  %d passed, 0 failed\033[0m\n' "${pass}"
  else
    printf '\033[1;31m  %d passed, %d failed\033[0m\n' "${pass}" "${fail}"
  fi
  echo
  note "For agent-task adversarial scenarios see: examples/workspaces/"
  note "UI:        ${WARDYN_URL}  (sign in with the admin token, docs/TRY-IT.md)"
  if [[ "${WARDYN_ADMIN_TOKEN}" == demo-admin-token ]]; then
    note "Admin API: Authorization: Bearer ${WARDYN_ADMIN_TOKEN}"
  else
    # shellcheck disable=SC2016 # the variable's name is the point: its value is not printed
    note 'Admin API: Authorization: Bearer $WARDYN_ADMIN_TOKEN'
  fi
  note "Tear down: docker compose -f ${COMPOSE_FILE} down -v"
  echo
  [[ ${fail} -eq 0 && $((pass + fail)) -gt 0 ]]
}
summary || exit 1
