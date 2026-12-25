# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# scripts/up-reset.sh — the destructive teardown machinery for scripts/up.sh:
# `reset` (wipe compose volumes, then re-up) and `reset-all` (full undo of
# local setup across both host and compose modes, no re-up). Split out of
# up.sh purely to keep that file under the repo's file-size gate
# (scripts/check-file-size.sh) — sourced by up.sh, never run standalone.
#
# Depends on names defined in up.sh itself (sourced before this file's
# functions are ever CALLED, which is all that matters for a POSIX-sourced
# file): REPO_ROOT, ENV_FILE, COMPOSE_FILE, compose(), _confirm(),
# _confirm_host_stop(), cmd_up(), plus log/warn/die from scripts/lib/common.sh.

# _unanswered WHAT — before anything is removed, a question docker did not answer stops the reset: "no answer" is not "absent".
_unanswered() { die "docker did not answer (\`$1\` failed), so what a reset would remove is not known. Nothing was removed; run it again once that works."; }

# _docker_present container|network|volume|image NAME… — prints the NAMEs (or full IDs) that exist, from one listing.
# Non-zero when the listing failed: then nothing is known, and no caller may take a NAME as absent. An `inspect` cannot
# tell the two apart: it fails for both.
_docker_present() {
  _dp_kind=$1; shift
  case "${_dp_kind}" in
    container) _dp_all="$(docker ps -a --no-trunc --format '{{.ID}},{{.Names}}')" || return 1 ;;
    network)   _dp_all="$(docker network ls --no-trunc --format '{{.ID}},{{.Name}}')" || return 1 ;;
    volume)    _dp_all="$(docker volume ls -q)" || return 1 ;;
    image)     _dp_all="$(docker image ls --format '{{.Repository}}:{{.Tag}}')" || return 1 ;;
    *)         return 1 ;;
  esac
  _dp_all=",$(printf '%s' "${_dp_all}" | tr '\n' ','),"
  for _dp_n in "$@"; do
    case "${_dp_all}" in *",${_dp_n},"*) printf '%s ' "${_dp_n}" ;; esac
  done
}

# _volume_holders NAME… — a line for each volume a container, running or stopped, still uses, naming those containers.
_volume_holders() {
  for _vh_v in "$@"; do
    _vh_by="$(docker ps -a --filter "volume=${_vh_v}" --format '{{.Names}}' 2>/dev/null | tr '\n' ' ' || true)"
    [ -z "${_vh_by}" ] || printf '\n    %s is used by: %s' "${_vh_v}" "${_vh_by}"
  done
}

# _compose_project — the project name compose gives this stack, which its volume names start with. Never guessed.
_compose_project() {
  _cp_all="$(compose config 2>/dev/null)" || _unanswered "docker compose config"
  _cp_name="$(printf '%s\n' "${_cp_all}" | awk '/^name:/{print $2}' | tr -d "\"'")"
  [ -n "${_cp_name}" ] || _unanswered "docker compose config"
  echo "${_cp_name}"
}

# _capture_hint — the site-config/secrets half of what a volume wipe destroys,
# plus the command that captures it. Shared by BOTH reset paths: this warning
# used to exist only on reset-all, so plain `make reset` named "Postgres and
# recordings" and took the corporate baseline with them unannounced — the stack
# comes back up looking healthy with sandbox egress silently unconfigured.
#
# The capture command is only printed when something can ANSWER it. `wardyn
# site-config get` runs INSIDE the wardynd container (containerized setup ships
# no host-side wardyn binary — it lives in the image, and nothing in the
# Makefile builds bin/), so on a stack that is already down the old
# unconditional hint handed the operator a command that could only print a
# connection error. Name a command that EXISTS and RESOLVES: this box may run a
# second dockerd, and wardyn_pick_docker_host already resolved which one, so
# echo it in rather than let a bare `docker compose` hit the default socket.
_capture_hint() {
  printf '  site-config + secrets (upstream proxy, artifact mirrors, SCM hosts) go too — they live in the Postgres volume.\n'
  _ch_up="$(compose ps -q --status running wardynd 2>/dev/null)" || _unanswered "docker compose ps"
  if [ -n "${_ch_up}" ]; then
    printf '  Capture first if this host needs them back:\n'
    printf '    %sdocker compose -f %s exec -T wardynd wardyn site-config get > corp-baseline.json\n' \
      "${DOCKER_HOST:+DOCKER_HOST=${DOCKER_HOST} }" "${COMPOSE_FILE#"${REPO_ROOT}/"}"
  else
    printf '  wardynd is NOT running, so nothing here can read them back — start the stack\n'
    printf '  (make compose-up) and capture before wiping, or accept the loss.\n'
  fi
  printf '  (host mode / built CLI:  wardyn site-config get > corp-baseline.json)\n'
}

# _host_state — the live host-mode wardynd the pidfile names: `host_wardynd_check`'s answer, the PID and the directory,
# or "none". Read before a question and again after the answer: another terminal may start or stop one meanwhile.
_host_state() {
  _hs_pid="$(cat "${HOME}/.wardyn/host-wardynd.pid" 2>/dev/null || true)"
  _hs_rc=0
  host_wardynd_check "${REPO_ROOT}" "${_hs_pid}" || _hs_rc=$?
  case "${_hs_rc}" in 1|3) echo none ;; *) echo "${_hs_rc} ${_hs_pid} ${HOST_WARDYND_CWD}" ;; esac
}

# reset — deliberate clean slate. `down` keeps the named volumes (postgres_data,
# recordings, audit) so runs + the append-only audit log survive a restart, which
# is what you want normally. reset REMOVES them, so the following `up` starts with
# an EMPTY Runs list — the honest "fresh like a new clone" state on a machine that
# has run Wardyn before. Irreversible, so it CONFIRMS (default No; headless needs
# WARDYN_FORCE_RESET=1). A live HOST-mode (`make setup`) daemon is offered a stop
# first: the containerized wardynd this brings up binds the same 127.0.0.1:8080,
# so leaving the host one running guarantees a port collision, not a second UI.
# That stop is gated SEPARATELY, on WARDYN_FORCE_STOP_HOST (_confirm_host_stop) —
# WARDYN_FORCE_RESET alone confirms only the (unrelated) volume wipe, so a
# headless `WARDYN_FORCE_RESET=1 make reset` never silently kills a host-mode
# daemon it didn't ask to touch.
# For the FULL undo (host daemon + rundir + compose, no re-up) use reset-all.
cmd_reset() {
  wardyn_setup_lock
  warn "reset REMOVES the compose volumes: Postgres (ALL runs + the append-only audit log) and recordings."
  warn "This is irreversible. Plain \`make compose-down\` keeps them; use that if you only want to stop the stack."
  _capture_hint
  _rs_proj="$(_compose_project)" || exit 1
  _host_seen="$(_host_state)"
  if [ "${_host_seen}" != none ]; then
    warn "A host-mode wardynd keeps its data in this same compose Postgres unless its WARDYN_PG_DSN names another: the wipe takes its runs, secrets and audit log too, even while it runs."
  fi
  _host_pid="$(cat "${HOME}/.wardyn/host-wardynd.pid" 2>/dev/null || true)"
  _host_rc=0
  host_wardynd_check "${REPO_ROOT}" "${_host_pid}" || _host_rc=$?
  if [ "${_host_rc}" = 4 ]; then
    warn "The host-mode wardynd of another checkout (${HOST_WARDYND_CWD}) is running (PID ${_host_pid}); reset leaves it alone."
    warn "The containerized wardynd this brings up needs its :8080: run \`make stop-host\` in that checkout first."
  elif [ "${_host_rc}" = 0 ] || [ "${_host_rc}" = 2 ]; then
    warn "Host-mode wardynd is running (PID ${_host_pid}) — the containerized wardynd this brings up needs its :8080."
    if _confirm_host_stop "Stop the host daemon first (make stop-host)?"; then
      make -C "${REPO_ROOT}" stop-host STOP_HOST_PID="${_host_pid}"
      _host_seen="$(_host_state)"
    else
      warn "Left the host daemon up — the fresh containerized wardynd will fail to bind :8080."
    fi
  fi
  if ! _confirm "Wipe the compose volumes and re-up?"; then
    [ -t 0 ] && { log "Aborted — nothing was removed."; exit 0; }
    exit 2
  fi
  [ "$(_host_state)" = "${_host_seen}" ] \
    || die "reset: a host-mode wardynd started or stopped while this waited for your answer. Nothing was removed; run it again."
  compose down -v --remove-orphans
  # compose exits 0 when it leaves a volume another container still uses.
  _rs_left="$(_docker_present volume "${_rs_proj}_postgres_data" "${_rs_proj}_audit" "${WARDYN_NS:-wardyn}-recordings")" \
    || die "reset is INCOMPLETE: docker did not answer whether the volumes are gone, so nothing was started. Run it again."
  # shellcheck disable=SC2086 — word-split names by construction
  [ -z "${_rs_left}" ] || die "reset is INCOMPLETE: still there, with the data in it: ${_rs_left}(another container uses it?).$(_volume_holders ${_rs_left})
  Nothing was started; remove those containers, then run it again."
  log "Volumes removed — bringing up a fresh, empty Wardyn"
  cmd_up
}

# reset-all — the TRUE fresh-install undo: everything `make setup` / `make
# compose-up` created, across BOTH modes (host daemon + compose stack), so an
# iteration loop can start each round from a genuinely clean box. Unlike
# `reset` it does NOT re-up — it leaves the machine clean and stops.
#
# ~/.wardyn is shared real estate (other tools keep source trees and scratch
# there), so removal is a NAMED ALLOWLIST of the files setup.sh /
# stage-claude-creds.sh create — never `rm -rf ~/.wardyn`. Everything else
# found there is reported as PRESERVED.
#
# Kept by default (flags to purge):
#   deploy/compose/.env  (--purge-env)     the persisted age key. Safe to keep:
#                                          `down -v` destroyed every secret
#                                          sealed under it, and the same key
#                                          just seals the next ones. Purge only
#                                          for a pristine first-contact baseline.
#   built :local images  (--purge-images)  the minutes-long rebuild set.
# Built binaries (bin/, ui/dist) are `make clean`'s job — not duplicated here.
_ra_mark() {  # _ra_mark 0|1 LABEL — one manifest line
  if [ "$1" = 1 ]; then printf '  [present] %s\n' "$2"; else printf '  [absent]  %s\n' "$2"; fi
}

# _ra_incomplete MSG — a step that did not finish: say so now, go on with the rest, and fail at the end.
_ra_incomplete() {
  warn "$1"
  _ra_undone="${_ra_undone}
  - $1"
}

# _ra_gone KIND WHAT NAME… — after a removal: a step left undone unless a listing that worked shows every NAME gone.
# The removal's own exit is no proof: wardynd may remove its sandboxes at the same moment, and `docker rm` then fails.
_ra_gone() {
  _rg_kind=$1; _rg_what=$2; shift 2
  if _rg_left="$(_docker_present "${_rg_kind}" "$@")"; then
    # shellcheck disable=SC2086 — word-split names by construction
    [ -z "${_rg_left}" ] || _ra_incomplete "could not remove these ${_rg_what}: ${_rg_left}$([ "${_rg_kind}" != volume ] || _volume_holders ${_rg_left})"
  else
    _ra_incomplete "docker did not answer whether these are gone, ${_rg_what}: $*"
  fi
}

# _ra_inventory — what this reset-all would remove, read-only, into the _ra_* names below and, for a comparison,
# _ra_facts. Taken before the question and again after the answer.
_ra_inventory() {
  _ra_proj="$(_compose_project)" || exit 1
  _ra_container_ids=$(compose ps -aq 2>/dev/null) || _unanswered "docker compose ps"
  _ra_containers=$(printf '%s\n' "${_ra_container_ids}" | grep -c . || true)

  # Enable every profile the file declares (sso, groundtruth, build-only, …) so
  # profile-gated volumes like tetragon_export are seen AND torn down too.
  _ra_profiles=""
  _ra_profile_names=$(compose config --profiles 2>/dev/null) || _unanswered "docker compose config --profiles"
  for _ra_p in ${_ra_profile_names}; do
    _ra_profiles="${_ra_profiles} --profile ${_ra_p}"
  done

  # Resolve the EXACT docker volume names this compose file owns (explicit
  # `name:` when set, else <project>_<logical>) — the same set `down -v`
  # removes. A project-label filter is NOT safe here: the label is just the
  # directory name ("compose"), which this repo's pre-rename eras (warden-*/
  # writ-*) share, and reset-all must never claim volumes that aren't its own.
  # The set is STATIC — docker-compose.yaml's top-level `volumes:` declares
  # exactly these six, unconditionally, regardless of which profiles are
  # active — so it is hardcoded here instead of derived via
  # `compose config --format json | jq`. That derivation used to make jq a
  # HARD dependency for an accurate manifest: absent jq (or `config` failing),
  # _ra_volnames silently resolved empty, every volume line below rendered
  # [absent], and the site-config/secrets [destroy] warning was suppressed
  # entirely — while `down -v` a few lines down still wiped them for real (a
  # false-negative consent prompt, not just a cosmetic gap). Only `recordings`
  # carries an explicit `name:` in docker-compose.yaml (namespaced by
  # WARDYN_NS, not the project); the other five follow compose's default
  # <project>_<logical> naming.
  _ra_volnames="${_ra_proj}_postgres_data ${_ra_proj}_audit ${_ra_proj}_registry_data ${_ra_proj}_groundtruth_token ${_ra_proj}_tetragon_export ${WARDYN_NS:-wardyn}-recordings"
  # shellcheck disable=SC2086 — word-split names by construction
  _ra_volumes="$(_docker_present volume ${_ra_volnames})" || _unanswered "docker volume ls"

  # The control-plane network name is DERIVED, never literal: docker-compose.yaml
  # names it ${WARDYN_NS:-wardyn}-internal (and hands wardynd the same value as
  # WARDYN_INTERNAL_NETWORK), and up.sh's own docker runs use that same form. A
  # hardcoded "wardyn-internal" here meant a namespaced install (WARDYN_NS=wardyn2)
  # reported and REMOVED the DEFAULT install's network — a foreign stack's — while
  # never touching its own.
  _ra_netname="${WARDYN_NS:-wardyn}-internal"
  _ra_net=0; _ra_net_attached=0
  _ra_net_name="$(_docker_present network "${_ra_netname}")" || _unanswered "docker network ls"
  if [ -n "${_ra_net_name}" ]; then
    _ra_net=1
    _ra_net_attached=$(docker network inspect -f '{{len .Containers}}' "${_ra_netname}") || _unanswered "docker network inspect ${_ra_netname}"
  fi

  # Per-run sandbox containers + their per-run internal networks: wardynd
  # launches these dynamically via the docker runner (internal/runner/docker/
  # naming.go), NOT as part of this compose project — `compose down`
  # (below) only tears down services declared in docker-compose.yaml, so a run
  # mid-flight when reset-all fires leaves these live and unlisted. Once -v
  # drops the Postgres volume a few lines down there is no run row left to
  # reconcile against either, so they become unreapable garbage. labelManaged tags
  # every wardynd-owned object and every per-run internal network is named
  # wardyn-int-<runID>, but another stack on this daemon (WARDYN_NS, a CI job, a
  # laptop runnerd) tags its own the same way. Since 0.9.4 each object also names its
  # deployment (the control-plane network, ${_ra_netname}): a different name is left
  # alone and listed [keep]. An object with no such label predates that and is reaped
  # as before.
  _ra_boxes=$(docker ps -a --no-trunc --filter "label=wardyn.managed=true" --format '{{.ID}} {{.Label "wardyn.deployment"}}') \
    || _unanswered "docker ps -a"
  _ra_boxnets=$(docker network ls --no-trunc --filter "name=^wardyn-int-" --format '{{.ID}} {{.Label "wardyn.deployment"}}') \
    || _unanswered "docker network ls"
  _ra_sandbox_ids=$(printf '%s\n' "${_ra_boxes}" | awk -v d="${_ra_netname}" 'NF == 1 || $2 == d { print $1 }')
  _ra_sandbox_containers=$(printf '%s\n' "${_ra_sandbox_ids}" | grep -c . || true)
  _ra_sandbox_net_ids=$(printf '%s\n' "${_ra_boxnets}" | awk -v d="${_ra_netname}" 'NF == 1 || $2 == d { print $1 }')
  _ra_sandbox_nets=$(printf '%s\n' "${_ra_sandbox_net_ids}" | grep -c . || true)
  _ra_foreign=$(printf '%s\n' "${_ra_boxes}" "${_ra_boxnets}" | awk -v d="${_ra_netname}" 'NF == 2 && $2 != d { n++ } END { print n + 0 }')

  # Its ID, compared and removed by: another container that takes the name meanwhile was not shown.
  _ra_testpg_id="$(docker ps -a --no-trunc --format '{{.ID}},{{.Names}}')" || _unanswered "docker ps -a"
  _ra_testpg_id=$(printf '%s\n' "${_ra_testpg_id}" | awk -F, '$2 == "wardyn-test-pg" { print $1 }')
  [ -n "${_ra_testpg_id}" ] && _ra_testpg=1 || _ra_testpg=0

  # ~/.wardyn: split into install files (ours to delete) vs preserved (not ours)
  _ra_install=""; _ra_preserved=""
  if [ -d "${_ra_rundir}" ]; then
    for _ra_e in "${_ra_rundir}"/* "${_ra_rundir}"/.[!.]*; do
      [ -e "${_ra_e}" ] || continue
      case "$(basename "${_ra_e}")" in
        setup.lock) ;;  # held by this run; removing a lock file would let two runs each lock their own
        host-wardynd.pid|host-wardynd.log|claude-creds|claude-subscription.json)
          _ra_install="${_ra_install}$(basename "${_ra_e}") " ;;
        *)
          _ra_preserved="${_ra_preserved}$(basename "${_ra_e}") " ;;
      esac
    done
  fi

  _ra_env_present=0
  [ -f "${ENV_FILE}" ] && _ra_env_present=1

  # shellcheck disable=SC2086 — word-split names by construction
  _ra_images_present="$(_docker_present image ${_ra_images})" || _unanswered "docker image ls"

  # Only what reset-all removes: another stack's objects, or how many containers a network has, may change meanwhile.
  # Sorted: the order of a listing says nothing.
  _ra_facts="$(printf '%s\n' "project ${_ra_proj}" "volumes ${_ra_volumes}" "network ${_ra_net}" "test-pg ${_ra_testpg_id}" \
    "files ${_ra_install}" "env ${_ra_env_present}" "images ${_ra_images_present}" \
    "${_ra_container_ids}" "${_ra_sandbox_ids}" "${_ra_sandbox_net_ids}" | sort)"
}

cmd_reset_all() {
  _ra_dry=0; _ra_purge_images=0; _ra_purge_env=0
  for _ra_a in "$@"; do
    case "${_ra_a}" in
      --dry-run)      _ra_dry=1 ;;
      --purge-images) _ra_purge_images=1 ;;
      --purge-env)    _ra_purge_env=1 ;;
      *) die "reset-all: unknown flag '${_ra_a}' (known: --dry-run --purge-images --purge-env)" ;;
    esac
  done
  [ "${_ra_dry}" = 1 ] || wardyn_setup_lock
  _ra_rundir="${HOME}/.wardyn"
  # :local is the current locally-built tag; the :demo variants are the
  # pre-rename generation still present on boxes that set up before it.
  _ra_images="wardyn/wardynd:local wardyn/wardyn-proxy:local wardyn/agent-base:local wardyn/agent-claude-code:local wardyn/agent-codex-cli:local wardyn/agent-aws-sso:local wardyn/agent-vscode:local wardyn/agent-oracle:local wardyn/wardyn-tetragon-ingest:local wardyn/wardynd:demo wardyn/wardyn-proxy:demo wardyn/agent-claude-code:demo wardyn/agent-codex-cli:demo wardyn/agent-oracle:demo wardyn/wardyn-tetragon-ingest:demo"
  # up.sh's pull-first path also leaves ghcr.io/cjohnstoniv/<img>:<version> behind; untagging :local alone keeps its layers.
  _ra_ver="$(grep -oE 'Version = "[^"]+"' "${REPO_ROOT}/internal/version/version.go" | head -1 | cut -d'"' -f2 || true)"
  if [ -n "${_ra_ver}" ]; then
    for _ra_n in wardynd wardyn-proxy agent-base agent-codex-cli agent-aws-sso; do _ra_images="${_ra_images} ghcr.io/cjohnstoniv/${_ra_n}:${_ra_ver}"; done
  fi

  # ── gather facts (read-only) ─────────────────────────────────────────
  _ra_host_seen="$(_host_state)"
  _ra_host_pid=$(cat "${_ra_rundir}/host-wardynd.pid" 2>/dev/null || true)
  _ra_host_live=0; _ra_host_keep=""; _ra_host_rc=0
  host_wardynd_check "${REPO_ROOT}" "${_ra_host_pid}" || _ra_host_rc=$?
  case "${_ra_host_rc}" in
    0) _ra_host_live=1 ;;
    2) _ra_host_keep="PID ${_ra_host_pid} looks like a host-mode wardynd, but its directory cannot be read" ;;
    4) _ra_host_keep="PID ${_ra_host_pid} is the host-mode wardynd of another checkout (${HOST_WARDYND_CWD})" ;;
  esac

  _ra_inventory
  _ra_seen="${_ra_facts}"

  # ── manifest ─────────────────────────────────────────────────────────
  log "reset-all — full undo of local Wardyn setup (daemon: ${DOCKER_HOST:-default socket}). Manifest:"
  if [ "${_ra_host_live}" = 1 ]; then
    _ra_mark 1 "host-mode wardynd (PID ${_ra_host_pid}, ~/.wardyn/host-wardynd.pid) — will be stopped, asked separately"
  elif [ -n "${_ra_host_keep}" ]; then
    printf '  [keep]    %s — reset-all removes nothing while it runs\n' "${_ra_host_keep}"
  else
    _ra_mark 0 "host-mode wardynd (no live PID)"
  fi
  _ra_mark "$([ "${_ra_containers:-0}" -gt 0 ] && echo 1 || echo 0)" "compose containers: ${_ra_containers:-0} (project '${_ra_proj}')"
  _ra_mark "$([ -n "${_ra_volumes}" ] && echo 1 || echo 0)" "compose volumes: ${_ra_volumes:-none }(runs + audit + recordings — IRREVERSIBLE)"
  # The corporate baseline lives in Postgres, so the volume takes it too. Say so
  # HERE, while the operator can still capture it: otherwise the stack comes back
  # up looking healthy and sandbox egress is silently unconfigured.
  if [ -n "${_ra_volumes}" ]; then
    _capture_hint
  fi
  if [ "${_ra_net}" = 1 ]; then
    _ra_mark 1 "docker network ${_ra_netname} (${_ra_net_attached} attached — removed only if 0 remain after teardown)"
  else
    _ra_mark 0 "docker network ${_ra_netname}"
  fi
  _ra_mark "$([ "${_ra_sandbox_containers:-0}" -gt 0 ] && echo 1 || echo 0)" \
    "live per-run sandbox containers: ${_ra_sandbox_containers:-0} (this stack's wardyn.managed=true — compose down never touches these)"
  _ra_mark "$([ "${_ra_sandbox_nets:-0}" -gt 0 ] && echo 1 || echo 0)" \
    "per-run internal networks: ${_ra_sandbox_nets:-0} (wardyn-int-*)"
  [ "${_ra_foreign:-0}" -gt 0 ] && printf '  [keep]    sandbox containers/networks of OTHER Wardyn stacks on this daemon: %s (not labelled for %s)\n' "${_ra_foreign}" "${_ra_netname}"
  _ra_mark "${_ra_testpg}" "dev/e2e postgres container wardyn-test-pg (:55432)"
  _ra_mark "$([ -n "${_ra_install}" ] && echo 1 || echo 0)" "~/.wardyn install files: ${_ra_install:-none }(includes STAGED CLAUDE CREDS — re-stage after next setup)"
  [ -n "${_ra_preserved}" ] && printf '  [keep]    ~/.wardyn PRESERVED (not Wardyn setup'\''s): %s\n' "${_ra_preserved}"
  if [ "${_ra_purge_env}" = 1 ]; then
    _ra_mark "${_ra_env_present}" "deploy/compose/.env (age key) — --purge-env"
  else
    printf '  [keep]    deploy/compose/.env (age key; sealed secrets die with the volume, so keeping it is safe — --purge-env for a pristine baseline)\n'
  fi
  if [ "${_ra_purge_images}" = 1 ]; then
    _ra_mark "$([ -n "${_ra_images_present}" ] && echo 1 || echo 0)" "built images: ${_ra_images_present:-none}— --purge-images (minutes to rebuild)"
  else
    printf '  [keep]    built images (%s) — --purge-images to remove; rebuilds take minutes\n' "${_ra_images_present:-none present}"
  fi
  printf '  [note]    built binaries (bin/, ui/dist): use `make clean`\n'

  if [ "${_ra_dry}" = 1 ]; then
    log "Dry run — nothing was touched. After a real reset-all every line above reads [absent]."
    exit 0
  fi

  # Its pidfile, log, staged creds and Postgres volume are the ones below, so nothing is removed under it.
  [ -z "${_ra_host_keep}" ] || die "reset-all: ${_ra_host_keep}. Nothing was removed; stop it first (\`make stop-host\` in its own checkout), then run this again."

  # ── consent, then act on the facts above ─────────────────────────────
  warn "This removes everything marked [present]: all runs, the audit log, recordings, and staged Claude creds."
  if ! _confirm "Proceed with reset-all?"; then
    [ -t 0 ] && { log "Aborted — nothing was removed."; exit 0; }
    exit 2
  fi

  # Stopping the daemon has its own yes (WARDYN_FORCE_STOP_HOST), as in reset; nothing is removed under a running one.
  if [ "${_ra_host_live}" = 1 ] && ! _confirm_host_stop "Stop the host daemon (PID ${_ra_host_pid})? reset-all removes nothing while it runs."; then
    [ -t 0 ] && { log "Aborted — nothing was removed."; exit 0; }
    warn "Nothing was removed."
    exit 2
  fi

  [ "$(_host_state)" = "${_ra_host_seen}" ] \
    || die "reset-all: a host-mode wardynd started or stopped while this waited for your answer. Nothing was removed; run it again."
  _ra_inventory
  [ "${_ra_facts}" = "${_ra_seen}" ] \
    || die "reset-all: what it would remove changed while this waited for your answer. Nothing was removed; run it again to see the new list."
  _ra_undone=""

  if [ "${_ra_host_live}" = 1 ]; then
    make -C "${REPO_ROOT}" stop-host STOP_HOST_PID="${_ra_host_pid}" \
      || die "reset-all: the host-mode wardynd was not stopped. Nothing was removed."
  fi

  # Reap per-run sandbox containers + their internal networks BEFORE compose
  # down/-v drops the Postgres volume — compose down never touches these (see
  # the manifest-gathering comment above), and once the volume is gone there is
  # no run row left to reconcile them against. Containers first: a network
  # with an attached container refuses `network rm`.
  if [ -n "${_ra_sandbox_ids}" ]; then
    # shellcheck disable=SC2086 — word-split container ids by construction
    docker rm -f ${_ra_sandbox_ids} >/dev/null 2>&1 || true
    # shellcheck disable=SC2086
    _ra_gone container "per-run sandbox containers (label wardyn.managed=true)" ${_ra_sandbox_ids}
  fi
  if [ -n "${_ra_sandbox_net_ids}" ]; then
    # shellcheck disable=SC2086 — word-split network ids by construction
    docker network rm ${_ra_sandbox_net_ids} >/dev/null 2>&1 || true
    # shellcheck disable=SC2086
    _ra_gone network "per-run internal networks (wardyn-int-*; containers still attached?)" ${_ra_sandbox_net_ids}
  fi

  # shellcheck disable=SC2086 — _ra_profiles is a flat flag list by construction
  compose ${_ra_profiles} down -v --remove-orphans \
    || _ra_incomplete "compose down failed (its error is above): containers and volumes of project '${_ra_proj}' may remain"
  if _ra_left=$(compose ps -aq 2>/dev/null); then
    [ -z "${_ra_left}" ] || _ra_incomplete "containers of project '${_ra_proj}' are still there"
  else
    _ra_incomplete "docker did not answer whether the containers of project '${_ra_proj}' are gone"
  fi
  # compose exits 0 when it leaves a volume another container still uses.
  # shellcheck disable=SC2086 — word-split names by construction
  [ -z "${_ra_volumes}" ] || _ra_gone volume "volumes, with the data in them" ${_ra_volumes}

  # run-host.sh creates this network OUTSIDE compose ownership (the source of
  # setup.sh's "incorrect label" recovery dance) — remove it when nothing is
  # attached so the next setup recreates it cleanly; a busy network is left alone.
  if [ "${_ra_net}" = 1 ]; then
    docker network rm "${_ra_netname}" >/dev/null 2>&1 || true
    if _ra_left="$(_docker_present network "${_ra_netname}")"; then
      if [ -n "${_ra_left}" ]; then
        case "$(docker network inspect -f '{{len .Containers}}' "${_ra_netname}" 2>/dev/null || true)" in
          ''|0) _ra_incomplete "could not remove the network ${_ra_netname}" ;;
          *)    warn "${_ra_netname} still has attached containers — left in place" ;;
        esac
      fi
    else
      _ra_incomplete "docker did not answer whether the network ${_ra_netname} is gone"
    fi
  fi

  # -v: also drop the anonymous pgdata volume docker auto-created for it
  if [ "${_ra_testpg}" = 1 ]; then
    docker rm -f -v "${_ra_testpg_id}" >/dev/null 2>&1 || true
    _ra_gone container "dev/e2e postgres containers (wardyn-test-pg)" "${_ra_testpg_id}"
  fi

  # Allowlist only — never `rm -rf ~/.wardyn` (see comment above).
  if [ "$(_host_state)" = none ]; then
    rm -f "${_ra_rundir}/host-wardynd.pid" "${_ra_rundir}/host-wardynd.log" || _ra_incomplete "could not remove the host-wardynd files in ${_ra_rundir}"
  else
    _ra_incomplete "a host-mode wardynd started during this reset: its pidfile and log were kept, and its database may be gone (make stop-host stops it)"
  fi
  rm -rf "${_ra_rundir}/claude-creds" "${_ra_rundir}/claude-subscription.json" || _ra_incomplete "could not remove the staged Claude creds in ${_ra_rundir}"

  if [ "${_ra_purge_env}" = 1 ]; then
    rm -f "${ENV_FILE}" || _ra_incomplete "could not remove ${ENV_FILE}"
  fi

  if [ "${_ra_purge_images}" = 1 ] && [ -n "${_ra_images_present}" ]; then
    for _ra_img in ${_ra_images_present}; do docker rmi "${_ra_img}" >/dev/null 2>&1 || true; done
    # shellcheck disable=SC2086 — word-split names by construction
    _ra_gone image "images (in use?)" ${_ra_images_present}
  fi

  [ -z "${_ra_undone}" ] || die "reset-all is INCOMPLETE:${_ra_undone}
  Clear what is named above, then run it again."
  log "Clean. Verify: scripts/up.sh reset-all --dry-run   (every line should read [absent])"
  log "Next: make setup (asks; Enter = containerized)  or  make compose-up (containerized, no prompt)"
}
