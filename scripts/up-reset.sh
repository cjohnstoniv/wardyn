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
  if [ -n "$(compose ps -q --status running wardynd 2>/dev/null)" ]; then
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
  warn "reset REMOVES the compose volumes: Postgres (ALL runs + the append-only audit log) and recordings."
  warn "This is irreversible. Plain \`make compose-down\` keeps them; use that if you only want to stop the stack."
  _capture_hint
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
      make -C "${REPO_ROOT}" stop-host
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

# _ra_any_left container|network ID… — true when one of them still exists. wardynd may remove its own sandboxes at the
# same moment, and `docker rm` then fails on one that is gone.
_ra_any_left() {
  _al_kind=$1; shift
  for _al_id in "$@"; do docker "${_al_kind}" inspect "${_al_id}" >/dev/null 2>&1 && return 0; done
  return 1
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

  _ra_proj=$(compose config 2>/dev/null | awk '/^name:/{print $2; exit}')
  [ -n "${_ra_proj}" ] || _ra_proj=compose
  _ra_containers=$(compose ps -aq 2>/dev/null | grep -c . || true)

  # Enable every profile the file declares (sso, groundtruth, build-only, …) so
  # profile-gated volumes like tetragon_export are seen AND torn down too.
  _ra_profiles=""
  for _ra_p in $(compose config --profiles 2>/dev/null); do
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
  _ra_volumes=""
  for _ra_v in ${_ra_volnames}; do
    docker volume inspect "${_ra_v}" >/dev/null 2>&1 && _ra_volumes="${_ra_volumes}${_ra_v} "
  done

  # The control-plane network name is DERIVED, never literal: docker-compose.yaml
  # names it ${WARDYN_NS:-wardyn}-internal (and hands wardynd the same value as
  # WARDYN_INTERNAL_NETWORK), and up.sh's own docker runs use that same form. A
  # hardcoded "wardyn-internal" here meant a namespaced install (WARDYN_NS=wardyn2)
  # reported and REMOVED the DEFAULT install's network — a foreign stack's — while
  # never touching its own.
  _ra_netname="${WARDYN_NS:-wardyn}-internal"
  _ra_net=0; _ra_net_attached=0
  if docker network inspect "${_ra_netname}" >/dev/null 2>&1; then
    _ra_net=1
    _ra_net_attached=$(docker network inspect -f '{{len .Containers}}' "${_ra_netname}" 2>/dev/null || echo 0)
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
  _ra_sandbox_ids=$(docker ps -a --filter "label=wardyn.managed=true" --format '{{.ID}} {{.Label "wardyn.deployment"}}' 2>/dev/null \
    | awk -v d="${_ra_netname}" 'NF == 1 || $2 == d { print $1 }' || true)
  _ra_sandbox_containers=$(printf '%s\n' "${_ra_sandbox_ids}" | grep -c . || true)
  _ra_sandbox_net_ids=$(docker network ls --filter "name=^wardyn-int-" --format '{{.ID}} {{.Label "wardyn.deployment"}}' 2>/dev/null \
    | awk -v d="${_ra_netname}" 'NF == 1 || $2 == d { print $1 }' || true)
  _ra_sandbox_nets=$(printf '%s\n' "${_ra_sandbox_net_ids}" | grep -c . || true)
  _ra_foreign=$({ docker ps -a --filter "label=wardyn.managed=true" --format '{{.ID}} {{.Label "wardyn.deployment"}}' 2>/dev/null
                  docker network ls --filter "name=^wardyn-int-" --format '{{.ID}} {{.Label "wardyn.deployment"}}' 2>/dev/null; } \
    | awk -v d="${_ra_netname}" 'NF == 2 && $2 != d { n++ } END { print n + 0 }' || true)

  _ra_testpg=0
  docker inspect wardyn-test-pg >/dev/null 2>&1 && _ra_testpg=1

  # ~/.wardyn: split into install files (ours to delete) vs preserved (not ours)
  _ra_install=""; _ra_preserved=""
  if [ -d "${_ra_rundir}" ]; then
    for _ra_e in "${_ra_rundir}"/* "${_ra_rundir}"/.[!.]*; do
      [ -e "${_ra_e}" ] || continue
      case "$(basename "${_ra_e}")" in
        host-wardynd.pid|host-wardynd.log|claude-creds|claude-subscription.json)
          _ra_install="${_ra_install}$(basename "${_ra_e}") " ;;
        *)
          _ra_preserved="${_ra_preserved}$(basename "${_ra_e}") " ;;
      esac
    done
  fi

  _ra_env_present=0
  [ -f "${ENV_FILE}" ] && _ra_env_present=1

  _ra_images_present=""
  for _ra_img in ${_ra_images}; do
    docker image inspect "${_ra_img}" >/dev/null 2>&1 && _ra_images_present="${_ra_images_present}${_ra_img} "
  done

  # ── manifest ─────────────────────────────────────────────────────────
  log "reset-all — full undo of local Wardyn setup (daemon: ${DOCKER_HOST:-default socket}). Manifest:"
  if [ "${_ra_host_live}" = 1 ]; then
    _ra_mark 1 "host-mode wardynd (PID ${_ra_host_pid}, ~/.wardyn/host-wardynd.pid) — will be stopped"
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

  [ "$(_host_state)" = "${_ra_host_seen}" ] \
    || die "reset-all: a host-mode wardynd started or stopped while this waited for your answer. Nothing was removed; run it again."
  _ra_undone=""

  [ "${_ra_host_live}" = 1 ] && make -C "${REPO_ROOT}" stop-host

  # Reap per-run sandbox containers + their internal networks BEFORE compose
  # down/-v drops the Postgres volume — compose down never touches these (see
  # the manifest-gathering comment above), and once the volume is gone there is
  # no run row left to reconcile them against. Containers first: a network
  # with an attached container refuses `network rm`.
  if [ -n "${_ra_sandbox_ids}" ]; then
    # shellcheck disable=SC2086 — word-split container ids by construction
    docker rm -f ${_ra_sandbox_ids} >/dev/null 2>&1 || ! _ra_any_left container ${_ra_sandbox_ids} \
      || _ra_incomplete "could not remove some per-run sandbox containers (label wardyn.managed=true)"
  fi
  if [ -n "${_ra_sandbox_net_ids}" ]; then
    # shellcheck disable=SC2086 — word-split network ids by construction
    docker network rm ${_ra_sandbox_net_ids} >/dev/null 2>&1 || ! _ra_any_left network ${_ra_sandbox_net_ids} \
      || _ra_incomplete "some per-run internal networks (wardyn-int-*) still have attached containers — left in place"
  fi

  # shellcheck disable=SC2086 — _ra_profiles is a flat flag list by construction
  compose ${_ra_profiles} down -v --remove-orphans \
    || _ra_incomplete "compose down failed (its error is above): containers and volumes of project '${_ra_proj}' may remain"
  # compose exits 0 when it leaves a volume another container still uses.
  for _ra_v in ${_ra_volumes}; do
    ! docker volume inspect "${_ra_v}" >/dev/null 2>&1 || _ra_incomplete "volume ${_ra_v} is still there, with the data in it"
  done

  # run-host.sh creates this network OUTSIDE compose ownership (the source of
  # setup.sh's "incorrect label" recovery dance) — remove it when nothing is
  # attached so the next setup recreates it cleanly; a busy network is left alone.
  if docker network inspect "${_ra_netname}" >/dev/null 2>&1; then
    docker network rm "${_ra_netname}" >/dev/null 2>&1 \
      || warn "${_ra_netname} still has attached containers — left in place"
  fi

  # -v: also drop the anonymous pgdata volume docker auto-created for it
  if [ "${_ra_testpg}" = 1 ]; then
    docker rm -f -v wardyn-test-pg >/dev/null 2>&1 || _ra_incomplete "could not remove the container wardyn-test-pg"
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

  if [ "${_ra_purge_images}" = 1 ]; then
    for _ra_img in ${_ra_images_present}; do
      docker rmi "${_ra_img}" >/dev/null 2>&1 || _ra_incomplete "could not remove the image ${_ra_img} (in use?)"
    done
  fi

  [ -z "${_ra_undone}" ] || die "reset-all is INCOMPLETE:${_ra_undone}
  Clear what is named above, then run it again."
  log "Clean. Verify: scripts/up.sh reset-all --dry-run   (every line should read [absent])"
  log "Next: make setup (asks; Enter = containerized)  or  make compose-up (containerized, no prompt)"
}
