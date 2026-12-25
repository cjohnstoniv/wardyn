#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Wardyn unified setup — ONE command that detects your host and, for every piece of
# host state it could use (git credentials), shows you WHAT it found and WHAT it
# would do with it, then asks before acting. It does what it can without sudo and
# launches the right mode with the UI already reflecting reality. Nothing that
# touches a credential happens without an explicit choice — no credential is
# copied, imported, or a volume destroyed unless you say so (interactively) or set
# the matching opt-in env var (non-interactively). Model access is never read from
# this host: each person connects their own under Settings -> Model providers.
#
# Deployment: ONE front door, two supported single-user setups. Interactively
# it asks which (Enter = containerized); headless it defaults to containerized,
# and WARDYN_SETUP_MODE picks explicitly for scripts.
#  - CONTAINERIZED mode (default, recommended): the compose stack — wardynd runs
#    in a container on wardyn-internal, so sandbox→control-plane callbacks route
#    in-network. This is the fix for Docker Desktop + WSL2 NAT (workspace
#    Record/replay). Model access is set up in the console after launch
#    (Settings -> Model providers). Delegates to scripts/up.sh up.
#  - HOST mode (advanced escape hatch): wardynd runs as you on this machine and
#    launches sandboxes on your Docker daemon. Skips the container; not
#    recommended on Docker Desktop + WSL2 (Record/replay won't route).
#
# TEAM (multi-user) mode: a packaged one-command setup does not exist, but
# admin/member RBAC + SSO shipped in v0.5 — see docs/OPERATIONS.md §Multi-user
# and deploy/compose/README.md for the admin's recipe (Dex/OIDC +
# WARDYN_OIDC_ROLE_MAP). Joining a deployment someone else runs, not setting
# one up? You don't need this script — see docs/USERS.md.
# WARDYN_SETUP_MODE=team prints that notice and exits.
#
# Barriers (Fence/Wall/Vault) that need a package install (gVisor, Kata) require sudo —
# this script NEVER runs sudo silently. It detects what's present and prints the exact
# commands for anything missing, so you stay in control of privileged changes.
#
# Usage:  ./scripts/setup.sh                 (asks containerized vs host; headless = containerized)
#         WARDYN_SETUP_MODE=local ...        (host mode, no prompt)
#         WARDYN_SETUP_MODE=container ...    (containerized single-user stack, no prompt)
#         WARDYN_SETUP_MODE=team ...         (prints the admin/member RBAC + SSO recipe, exits)
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# Shared shell helpers (os_kind, wardyn_pick_docker_host, image_missing, …).
# Sourced FIRST so the host guard below runs off the canonical os_kind() rather
# than a second, drift-prone copy of the same ladder.
. "$ROOT/scripts/lib/common.sh"
# finish_unhealthy_launch — kept in its own file, not inline, because this
# file is on check-file-size.sh's frozen allowlist (see that file's own
# comment for why).
. "$ROOT/scripts/lib/setup-launch.sh"
# shellcheck source=scripts/lib/runner-limits.sh
. "$ROOT/scripts/lib/runner-limits.sh"

# WSL2 must be detected BEFORE any native-Windows guard: some WSL2 shells (e.g.
# via WSLENV/interop) inherit $OS=Windows_NT from Windows even though this is a
# real Linux distro — checking that env var first would wrongly hard-exit a
# working WSL2 box. os_kind() checks the WSL indicators first and so returns
# `windows` only on a shell that really is native Windows. Computed once here
# and reused below — no second, divergent check later in the file.
OS_KIND="$(os_kind)"
IS_WSL=false; [ "$OS_KIND" = wsl ] && IS_WSL=true

# Fail fast on a native-Windows shell (cmd.exe/PowerShell/git-bash) — every
# docker/socket assumption below is POSIX and would otherwise fail later with a
# cryptic error.
[ "$OS_KIND" = windows ] && {
  printf 'native Windows shell detected. Install WSL2 + Docker Desktop (enable WSL integration), then run `make setup` INSIDE your WSL distro — not from cmd.exe/PowerShell.\n' >&2
  exit 1; }

# ── tiny UI helpers ──────────────────────────────────────────────────────────
# warn() deliberately is NOT defined here: common.sh's `[warn] …` has always won
# (it was sourced after this block), so keeping it is what preserves the console
# output operators see today.
if [ -t 1 ]; then B="\033[1m"; G="\033[32m"; C="\033[36m"; R="\033[0m"; else B=""; G=""; C=""; R=""; fi
say()  { printf "%b\n" "$*"; }
ok()   { printf "  ${G}✓${R} %s\n" "$*"; }
info() { printf "  ${C}·${R} %s\n" "$*"; }
hd()   { printf "\n${B}%s${R}\n" "$*"; }

# ask_yn PROMPT DEFAULT(y|n) -> returns 0 for yes, 1 for no. Non-interactive
# (no TTY on stdin) returns the DEFAULT without prompting — callers gate a
# credential write on an explicit env flag BEFORE calling, so a headless run
# never writes a secret just because the default here is "y". Empty input (Enter)
# and EOF take the default; an UNRECOGNIZED answer re-asks rather than silently
# taking the default — a typo at a default-yes credential prompt must not stage.
ask_yn() {
  local prompt="$1" def="$2" a
  if [ ! -t 0 ]; then [ "$def" = y ] && return 0 || return 1; fi
  while :; do
    if [ "$def" = y ]; then printf "  %s [Y/n] " "$prompt"; else printf "  %s [y/N] " "$prompt"; fi
    read -r a || a=""   # EOF -> empty -> default
    case "$a" in
      y|Y|yes|YES) return 0;;
      n|N|no|NO)   return 1;;
      "")          [ "$def" = y ] && return 0 || return 1;;
      *)           warn "Please answer y or n.";;
    esac
  done
}

# ── daemon selection: prefer a tier-capable native dockerd if one is present ──
# A dedicated native dockerd (own data-root) can register runsc/kata; Docker Desktop's
# managed engine resets custom runtimes on restart, so it's Fence-only. Honor an
# explicit DOCKER_HOST (any scheme, UNMANGLED); else pick the wardyn socket if it
# exists — via the shared picker up.sh/e2e-backend.sh/ci-run.sh already
# use. The picker also peeks at the active docker context to special-case Rancher
# Desktop, whose host ~/.rd/docker.sock is not bind-mountable (remaps the compose
# bind to the in-VM /var/run/docker.sock). (The old hand-rolled pick_daemon
# re-wrapped a tcp://ssh:// DOCKER_HOST as unix://tcp://… and hardcoded
# /var/run/docker.sock, bypassing docker-context resolution.)
wardyn_pick_docker_host
wardyn_setup_lock  # for the whole run, also across the exec into up.sh
DSOCK="${DOCKER_HOST:-unix:///var/run/docker.sock}"; DSOCK="${DSOCK#unix://}"

runtimes_json() { docker info -f '{{json .Runtimes}}' 2>/dev/null || echo '{}'; }

# ── DETECT ───────────────────────────────────────────────────────────────────
hd "Detecting your environment"
# IS_WSL was already computed above (before the native-Windows guard) — reused
# here, not re-checked, so there is exactly one WSL detection in this file.
$IS_WSL && info "WSL2 detected (host↔sandbox networking is split — the UI opens in your Windows browser)."

HAVE_DOCKER=false; docker version >/dev/null 2>&1 && HAVE_DOCKER=true
if ! $HAVE_DOCKER; then warn "docker not reachable at $DSOCK — start Docker and re-run."; exit 1; fi
# The daemon FLAVOR decides which warnings are real: Docker Desktop's engine
# lives in its own VM (WSL2 NAT swallows sandbox→wardynd callbacks; custom
# runtimes reset on restart); a native in-distro dockerd has neither problem.
DOCKER_OS="$(docker info -f '{{.OperatingSystem}}' 2>/dev/null || true)"
IS_DESKTOP=false; case "$DOCKER_OS" in *"Docker Desktop"*) IS_DESKTOP=true;; esac
ok "docker reachable ($(basename "$DSOCK")${DOCKER_OS:+ — ${DOCKER_OS}})"
if $IS_WSL && $IS_DESKTOP; then
  # The known host-mode gap on Docker Desktop + WSL2 default (NAT) networking:
  # host.docker.internal resolves to WINDOWS, not this distro, so sandbox→wardynd
  # callbacks are lost — workspace Verify results never report and Record captures
  # land empty. Only warn when the picked daemon actually IS Docker Desktop —
  # firing this on a native in-distro dockerd was a false alarm that taught users
  # to ignore it.
  warn "Docker Desktop + WSL2 (NAT networking): workspace recordings/replays won't complete in host mode."
  warn "Fixes: WSL2 mirrored networking ([wsl2] networkingMode=mirrored in %UserProfile%\\.wslconfig, then 'wsl --shutdown'),"
  warn "or run the containerized stack instead: make compose-up."
fi

RT="$(runtimes_json)"
HAVE_RUNSC=false; case "$RT" in *'"runsc"'*) HAVE_RUNSC=true;; esac
HAVE_KATA=false;  case "$RT" in *'"kata'*)  HAVE_KATA=true;;  esac
HAVE_KVM=false;   [ -e /dev/kvm ] && HAVE_KVM=true
ok "Fence (runc) — always available"
$HAVE_RUNSC && ok "Wall (gVisor/runsc) — registered" || warn "Wall (gVisor/runsc) — not registered on this daemon"
if $HAVE_KATA; then ok "Vault (Kata microVM) — registered"; elif $HAVE_KVM; then warn "Vault (Kata) — not registered (but /dev/kvm present, so installable)"; else warn "Vault (Kata) — unavailable (no /dev/kvm)"; fi

# ── barrier install guidance (sudo — never run silently) ─────────────────────
missing_barriers=()
$HAVE_RUNSC || missing_barriers+=("Wall/gVisor")
{ $HAVE_KATA || ! $HAVE_KVM; } || missing_barriers+=("Vault/Kata")
if [ "${#missing_barriers[@]}" -gt 0 ]; then
  hd "Optional: install stronger barriers (needs sudo — run these yourself)"
  say "  Wardyn works now with the barriers above. To add the missing ones on a"
  say "  ${B}native dockerd${R} (not Docker Desktop), register the runtime in"
  say "  /etc/docker/daemon.json and restart docker. Examples:"
  $HAVE_RUNSC || say "    ${C}Wall (gVisor):${R} install runsc, then add  \"runsc\": { \"path\": \"/usr/bin/runsc\" }"
  { $HAVE_KATA || ! $HAVE_KVM; } || say "    ${C}Vault (Kata):${R}  install kata-containers, then add  \"kata\": { \"runtimeType\": \"io.containerd.kata.v2\" }"
  say "  (Skip for now — you can add them later and re-run this command.)"
fi

# ── DECIDE: containerized is the DEFAULT (and recommended) mode — the compose
# stack, where sandbox→control-plane callbacks route in-network (the fix for the
# Docker Desktop + WSL2 NAT workspace-Verify/Record breakage) and model access is
# set up in the console (Settings -> Model providers). HOST mode (wardynd runs
# as you) is an advanced escape hatch. ONE front door: with a TTY and no explicit WARDYN_SETUP_MODE we
# ask (Enter = containerized); headless defaults to containerized too. TEAM (a
# packaged one-command multi-user setup) does not exist, but admin/member RBAC
# + SSO shipped in v0.5 — see docs/OPERATIONS.md §Multi-user for the recipe,
# or docs/USERS.md if you're joining a deployment someone else runs.
if [ -z "${WARDYN_SETUP_MODE:-}" ] && [ -t 0 ]; then
  hd "Where should the control plane run?"
  say "    1) containerized — the compose stack (default, recommended)"
  say "    2) host          — advanced: wardynd runs as you on this machine"
  if $IS_WSL && $IS_DESKTOP; then
    info "WSL2 + Docker Desktop (NAT) detected: keep 1 —"
    info "host mode's workspace Verify/Record callbacks don't route there."
  fi
  while :; do
    printf "  Choice [1/2] (Enter = 1): "
    read -r _mode || _mode=""
    case "${_mode}" in
      ""|1|container*)    WARDYN_SETUP_MODE=container; break;;
      2|host|local)       WARDYN_SETUP_MODE=local; break;;
      *)                  warn "Please answer 1 or 2.";;
    esac
  done
fi
case "${WARDYN_SETUP_MODE:-container}" in
  container)
    # ── Which host folder may Wardyn onboard? ─────────────────────────────
    # The containerized daemon is SEALED: it sees only what this root mounts
    # in, and with none configured every local-directory onboard fails with a
    # "not visible from the sealed daemon" 422. Ask ONCE here (the front
    # door), remember the answer in deploy/compose/.env, and let an explicit
    # WARDYN_WORKSPACES_ROOT env win without prompting (scripts/CI).
    if [ -z "${WARDYN_WORKSPACES_ROOT:-}" ] && [ -t 0 ]; then
      _prev_root="$(env_get "${ROOT}/deploy/compose/.env" WARDYN_WORKSPACES_ROOT 2>/dev/null || true)"
      hd "Which folder may Wardyn onboard as local directories?"
      say "  Runs can only mount directories UNDER this folder (a parent of your projects"
      say "  works well). Leave empty to keep the daemon sealed — repo onboarding still"
      say "  works, and you can re-run 'make setup' to change it any time."
      if [ -n "${_prev_root}" ]; then
        printf "  Folder [%s]: " "${_prev_root}"
      else
        printf "  Folder [sealed]: "
      fi
      read -r _root || _root=""
      _root="${_root:-${_prev_root}}"
      # ~ expansion for a typed path; a pasted absolute path passes through.
      case "${_root}" in "~"|"~/"*) _root="${HOME}${_root#\~}";; esac
      if [ -n "${_root}" ]; then
        if workspaces_root_too_broad "${_root}"; then
          warn "That is your home directory or a folder above it — too broad to mount into the daemon."
          warn "Pick a projects folder under it (e.g. ${HOME}/projects); keeping the previous setting."
          _root="${_prev_root}"
        elif [ ! -d "${_root}" ]; then
          warn "${_root} is not a directory; keeping the previous setting."
          _root="${_prev_root}"
        fi
      fi
      WARDYN_WORKSPACES_ROOT="${_root}"
      export WARDYN_WORKSPACES_ROOT
    fi
    # The same rule holds for a root from the environment or remembered in .env.
    _eff_root="${WARDYN_WORKSPACES_ROOT:-$(env_get "${ROOT}/deploy/compose/.env" WARDYN_WORKSPACES_ROOT 2>/dev/null || true)}"
    if [ -n "${_eff_root}" ] && workspaces_root_too_broad "${_eff_root}"; then
      die "WARDYN_WORKSPACES_ROOT=${_eff_root} is your home directory or a folder above it, so the daemon would see ~/.ssh, ~/.aws and the rest of home. Point it at a dedicated directory (e.g. ${HOME}/projects) in your shell or deploy/compose/.env, then run make setup again."
    fi
    if [ -n "${WARDYN_WORKSPACES_ROOT:-}" ]; then
      env_set "${ROOT}/deploy/compose/.env" WARDYN_WORKSPACES_ROOT "${WARDYN_WORKSPACES_ROOT}"
      ok "Local directories under ${WARDYN_WORKSPACES_ROOT} can be onboarded (remembered in deploy/compose/.env)"
    fi

    hd "Containerized mode — delegating to scripts/up.sh up"
    info "wardynd runs in a container on wardyn-internal: sandbox→control-plane callbacks route"
    info "in-network (the Docker Desktop + WSL2 NAT workspace-Verify/Record fix). Set up model"
    info "access after launch in the console: Settings -> Model providers."
    info "Offline host, or a mirror that hasn't onboarded pnpm? A failed image pull falls back to"
    info "building from this checkout automatically (WARDYN_BUILD_LOCAL=1 forces that path) — see"
    info "docs/adoption/make-setup-requires-ui-stage-on-pnpm-less-mirror.md."
    exec ./scripts/up.sh up
    ;;
  local|host) ;;
  team)
    hd "A packaged one-command multi-user (team) setup does not exist"
    warn "There is no team-mode installer here — but admin/member RBAC + SSO (Dex/OIDC,"
    warn "WARDYN_OIDC_ROLE_MAP) shipped in v0.5 on top of the same compose control plane."
    warn "See docs/OPERATIONS.md §Multi-user and deploy/compose/README.md for the admin's recipe."
    warn "Joining a deployment someone else runs, not setting one up? See docs/USERS.md — you"
    warn "don't need this script at all."
    warn "What this script sets up today, both single-user: CONTAINERIZED mode ('make setup' /"
    warn "Enter at the prompt — the compose stack, the default) and HOST mode"
    warn "(WARDYN_SETUP_MODE=local — advanced: wardynd runs as you on this machine)."
    exit 2
    ;;
  *)
    warn "WARDYN_SETUP_MODE='${WARDYN_SETUP_MODE:-local}' is not valid. Supported: container (the"
    warn "compose stack — the default), or local/host (advanced host mode). 'team' prints the"
    warn "admin/member RBAC + SSO recipe (docs/OPERATIONS.md §Multi-user) instead of installing anything."
    exit 2
    ;;
esac
ok "Mode: host (local) — advanced; containerized is the default"

# ── ACT (host mode only; no packaged team installer, so there is no team branch here —
# admin/member RBAC + SSO run on the same compose stack, see docs/OPERATIONS.md §Multi-user) ──
# local / host mode
hd "Setting up local (host) mode"

# ── Model access: connect at RUNTIME, not during install ─────────────────────
# This installer never reads or copies a host model credential. Every person
# connects their own under Settings -> Model providers in the console.
hd "Model access"
say "  Once Wardyn is up, an admin adds a provider under Settings -> Model providers and"
say "  each person connects their own credential there (Claude subscription sign-in,"
say "  an API key, or AWS Bedrock)."

# Ensure the local binaries + UI are built (host mode serves ./bin/wardynd + ui/dist).
if local_build_needed; then
  hd "Building wardynd + UI (first run, or the sources changed)"
  # go.mod pins `toolchain go1.27.5`, so the default GOTOOLCHAIN=auto tries to
  # FETCH that toolchain — which a corporate proxy that blocks the public Go
  # proxy denies, even though the locally-installed Go already satisfies the
  # `go 1.27.0` directive. Retry with GOTOOLCHAIN=local (use the installed Go, no
  # download) so a proxied/offline host still builds.
  if ! (go build -tags docker -o bin/wardynd ./cmd/wardynd && go build -o bin/wardyn ./cmd/wardyn); then
    warn "go build failed (a proxy may be blocking the pinned toolchain fetch) — retrying with the locally-installed Go (GOTOOLCHAIN=local)…"
    GOTOOLCHAIN=local go build -tags docker -o bin/wardynd ./cmd/wardynd
    GOTOOLCHAIN=local go build -o bin/wardyn ./cmd/wardyn
  fi
  # `pnpm install --frozen-lockfile` first (a fresh clone has no node_modules;
  # behind a corp registry it also picks up ui/.npmrc) — reproducible, and matches
  # the `make ui` target + the sibling install sites.
  ( cd ui && pnpm install --frozen-lockfile && pnpm build )
  ok "built"
fi

# Build the per-run agent images if missing (first run only; slow). Without them
# the very first run fails at pull time ("registry: denied") on the locally-built
# :local tags, because those tags exist in no registry. Docker is already
# confirmed reachable above (setup exits early otherwise), so no extra guard is
# needed here. Progress streams so a slow first-run build is visibly happening,
# not a silent hang. The oracle image (a deterministic e2e stand-in, no LLM) is
# deliberately NOT built here — the e2e scripts that use it build it themselves;
# a first-time user never runs it.
hd "Agent images (per-run sandboxes)"
for _img in base:wardyn/agent-base:local \
            claude-code:wardyn/agent-claude-code:local \
            codex-cli:wardyn/agent-codex-cli:local \
            aws-sso:wardyn/agent-aws-sso:local; do
  _img_dir="${_img%%:*}"; _img_tag="${_img#*:}"
  if image_missing "$_img_tag"; then
    info "Building ${_img_tag} (first run; this can take several minutes)…"
    if docker build -f "deploy/images/${_img_dir}/Dockerfile" -t "$_img_tag" .; then
      ok "built ${_img_tag}"
    else
      warn "build failed for ${_img_tag} — runs naming this agent fail until 'make agent-images'"
      AGENT_IMAGE_WARN=1  # surfaced again in the end-of-setup summary
    fi
  else
    ok "present: ${_img_tag}"
  fi
done
unset _img _img_dir _img_tag

# Persist a stable secret-store age key so secrets in Postgres survive restarts.
# Host mode reads WARDYN_AGE_KEY from deploy/compose/.env (run-host.sh); WITHOUT a
# persisted key, wardynd mints a throwaway one each run and then can't decrypt the
# secrets a prior run seeded ("age decrypt: no identity matched any of the
# recipients") — it fails to start. Mirror what the team path (scripts/up.sh) does.
AGE_ENV="deploy/compose/.env"
mkdir -p "$(dirname "$AGE_ENV")"
# The age key is the secret-store MASTER key (it decrypts every stored secret), so
# this file must be owner-only. Create it 0600 (umask) and hard-enforce 0600 even
# if it pre-existed with looser perms — before any secret is written to it.
(umask 077; touch "$AGE_ENV")
chmod 600 "$AGE_ENV" 2>/dev/null || true
_age="$(env_age_key "$AGE_ENV")" || die "${AGE_ENV} sets a WARDYN_AGE_KEY this script cannot read, and a new key beside it would lock every stored secret. Write the line as WARDYN_AGE_KEY=AGE-SECRET-KEY-… (no variable, one line), check that you can read the file, then run make setup again."
if [ -z "$_age" ]; then
  _age="$(./bin/wardynd -gen-age-key 2>/dev/null | grep -E '^AGE-SECRET-KEY-' | head -1 || true)"
  if [ -n "$_age" ]; then
    printf 'WARDYN_AGE_KEY=%s\n' "$_age" >> "$AGE_ENV"
    ok "Minted a persistent secret-store age key → ${AGE_ENV} (secrets survive restarts)."
  else
    warn "Could not mint an age key; secrets may not persist across restarts."
    AGE_KEY_WARN=1  # surfaced again in the end-of-setup summary
  fi
fi

URL="http://localhost:${WARDYN_UP_PORT:-8080}"
RUNDIR="${HOME}/.wardyn"; mkdir -p "$RUNDIR"
PIDFILE="${RUNDIR}/host-wardynd.pid"; LOGFILE="${RUNDIR}/host-wardynd.log"
# F10: create the wardynd log 0600 before anything writes to it. wardynd logs a
# WARNING containing an ephemeral age identity (public fingerprint only after the
# main.go fix, but keep the file owner-only regardless) — a world-readable log is a
# needless disclosure surface. prepare_host_log keeps a running daemon's log; only
# launch_wardynd's '>' redirect starts a fresh one, for the daemon it launches.
prepare_host_log "$LOGFILE"

# ensure_postgres: bring up the compose Postgres (loopback :5432) and wait until
# it is HEALTHY. A FRESH volume runs initdb first (notably right after the stale-
# store `down -v` recovery below); wardynd exits if it connects mid-init.
# `up -d --wait` blocks on the service's compose healthcheck, which natively covers
# that slow first-run initdb — a fixed-length poll races it and a silent `up`
# failure would leave wardynd dialing a dead DB ("connection refused").
ensure_postgres() {
  info "Starting Postgres (compose, loopback :5432) and waiting for it to be healthy…"
  local out
  if out="$(docker compose -f deploy/compose/docker-compose.yaml up -d --wait --wait-timeout 150 postgres 2>&1)"; then
    ok "Postgres ready"; return 0
  fi
  # Network-ownership conflict: host-mode wardynd creates `wardyn-internal` itself
  # (not via compose), so a compose `up` that attaches postgres to it fails
  # instantly ("network ... was not created by compose"). If nothing is attached,
  # drop the stray network so compose can recreate it labeled, then retry once —
  # wardynd adopts compose's network on its next launch.
  case "$out" in
    *"not created by compose"*|*"incorrect label"*)
      if [ "$(docker network inspect wardyn-internal -f '{{len .Containers}}' 2>/dev/null || echo 1)" = "0" ]; then
        warn "Stray 'wardyn-internal' network (made by host-mode wardynd, not compose) — removing so compose can own it…"
        docker network rm wardyn-internal >/dev/null 2>&1 || true
        if out="$(docker compose -f deploy/compose/docker-compose.yaml up -d --wait --wait-timeout 150 postgres 2>&1)"; then
          ok "Postgres ready"; return 0
        fi
      fi
      ;;
  esac
  case "$out" in
    *unknown*flag*|*--wait*)
      # Pre-2.17 compose lacks --wait/--wait-timeout: fall back to a manual poll
      # (longer than before so a fresh-volume initdb on a slow disk fits).
      docker compose -f deploy/compose/docker-compose.yaml up -d postgres >/dev/null 2>&1 || true
      local ok_pg=false
      for _ in $(seq 1 120); do
        if docker compose -f deploy/compose/docker-compose.yaml exec -T postgres pg_isready -U wardyn -d wardyn >/dev/null 2>&1; then
          ok_pg=true; break
        fi
        sleep 1
      done
      $ok_pg && ok "Postgres ready" || warn "Postgres not ready after 120s — check 'docker compose -f deploy/compose/docker-compose.yaml ps postgres'."
      ;;
    *)
      warn "Postgres did not become healthy: $(printf '%s' "$out" | tail -n 2 | tr '\n' ' ')"
      warn "Inspect: docker compose -f deploy/compose/docker-compose.yaml ps postgres && docker compose -f deploy/compose/docker-compose.yaml logs postgres"
      ;;
  esac
}

# launch_wardynd: start wardynd detached and wait for /healthz. Sets WPID + healthy.
# nohup + </dev/null detaches; setsid (Linux only) adds a fresh session (macOS lacks it).
#
# Wait budget (B12b-F4): wardynd's own boot sequence is a fixed 90s connect
# PLUS -migrate-timeout/WARDYN_MIGRATE_TIMEOUT (default 5m) before /healthz ever
# binds (cmd/wardynd/main.go connectAndMigrate) — the same sum
# deploy/helm/wardyn/templates/deployment.yaml's startupProbe budgets for. The
# old 45s wait was well inside a plain migration's default budget, so a slow
# one (a new index on a large table) hit the "not healthy" branch below while
# wardynd was still working, not stuck.
launch_wardynd() {
  # run-host.sh defaults WARDYN_LISTEN to :8080 and never reads WARDYN_UP_PORT; hand it the port the
  # health probe below (URL) polls, so a non-default WARDYN_UP_PORT gets a listener there. Unset = :8080.
  if command -v setsid >/dev/null 2>&1; then
    WARDYN_LISTEN="${WARDYN_LISTEN:-:${WARDYN_UP_PORT:-8080}}" setsid nohup ./scripts/run-host.sh >"$LOGFILE" 2>&1 < /dev/null 9>&- &
  else
    WARDYN_LISTEN="${WARDYN_LISTEN:-:${WARDYN_UP_PORT:-8080}}" nohup ./scripts/run-host.sh >"$LOGFILE" 2>&1 < /dev/null 9>&- &
  fi
  WPID=$!
  echo "$WPID" > "$PIDFILE"
  healthy=false
  for _lw_i in $(seq 1 390); do
    if [ "$(curl -s -m2 -o /dev/null -w '%{http_code}' "$URL/healthz" 2>/dev/null)" = "200" ]; then healthy=true; break; fi
    kill -0 "$WPID" 2>/dev/null || break
    # R-10: the old 45s wait was short enough that the operator never needed a
    # progress line — it was over before anyone would think to check. At 390s,
    # total silence past the point a plain (non-migrating) boot would have
    # answered reads as "hung", not "still starting". One line, once.
    [ "${_lw_i}" = 45 ] && log "still waiting on wardynd's /healthz — a first migration can take up to WARDYN_MIGRATE_TIMEOUT (5m); watch $LOGFILE"
    sleep 1
  done
  unset _lw_i
}

ensure_postgres

# Already running? Leave it as-is and don't double-launch on the port.
if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE" 2>/dev/null)" 2>/dev/null; then
  ok "Wardyn is already running (host mode) — PID $(cat "$PIDFILE"), UI ${URL}."
  # A re-run finishes what a first run stopped at: the runner's limits (a runner with them is left alone).
  host_runner_limits "$URL"
  ok "Stop it with:  make stop-host"
  exit 0
fi

# Guard: if Wardyn already answers on :8080 (started elsewhere, no pidfile), don't
# launch a doomed second wardynd that just logs "address already in use". Ask WHO
# is answering before advising a stopper: on the DEFAULT (containerized) install
# the responder is the compose stack, which `make stop-host` cannot touch — it
# only kills a pidfile this installer wrote. Every path into the host branch
# routes through here, so this is also the guard for the headless
# `WARDYN_SETUP_MODE=local ./scripts/setup.sh` form.
if [ "$(curl -s -m2 -o /dev/null -w '%{http_code}' "$URL/healthz" 2>/dev/null)" = "200" ]; then
  if [ -n "$(docker compose -f deploy/compose/docker-compose.yaml ps -q wardynd 2>/dev/null)" ]; then
    warn "${URL} is served by the CONTAINERIZED (compose) stack, not host mode — leaving it as-is."
    warn "Set up model access there in the console: Settings -> Model providers."
    warn "Really want host mode? Stop the stack first:  make compose-down"
  else
    ok "Wardyn is already responding at ${URL} — leaving it as-is. (Not started by this installer, so it has no pidfile: stop whatever launched it.)"
  fi
  exit 0
fi

hd "Launching wardynd (host mode) in the background on ${URL}"
info "Runs as you and launches sandboxes on $(basename "$DSOCK")."
launch_wardynd

# Auto-recover from a stale secret store: if wardynd can't decrypt secrets a PRIOR
# run seeded with a now-lost throwaway key ("age decrypt: no identity matched any of
# the recipients"), the undecryptable secrets must be cleared so wardynd re-seeds its
# boot keys under the persistent key we just ensured. F6: scope the fix to the
# `secrets` table ONLY — the age-encrypted rows are the sole thing the lost key made
# unrecoverable; the audit log, run history, and recordings in the SAME Postgres
# volume are NOT encrypted under it and stay readable. The old `docker compose down -v`
# also destroyed all of that. TRUNCATE removes only the already-worthless secrets (any
# imported PAT was encrypted under the lost key too, so it's gone
# regardless) — but "lost" is only true when no other key is in play, so it asks first
# (stale_secrets_wipe_consent) — no volume wipe.
if ! $healthy && grep -q 'no identity matched any of the recipients' "$LOGFILE" 2>/dev/null; then
  warn "Stale secret store from an earlier run (encrypted with a lost throwaway key)."
  kill "$WPID" 2>/dev/null || true; rm -f "$PIDFILE"
  # Wait for the killed wardynd to release :8080 before relaunching — TRUNCATE takes
  # only ms (unlike the old down -v), so an immediate relaunch could race the dying
  # process and fail to bind ("address already in use").
  for _ in $(seq 1 10); do kill -0 "$WPID" 2>/dev/null || break; sleep 1; done
  if ! stale_secrets_wipe_consent "$AGE_ENV"; then
    warn "Skipped, and wardynd stays down. To clear them by hand: make stop-host && docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -c 'TRUNCATE secrets;'"
  elif docker compose -f deploy/compose/docker-compose.yaml exec -T postgres \
       psql -U wardyn -d wardyn -c 'TRUNCATE secrets;' >/dev/null 2>&1; then
    ok "Cleared the undecryptable secrets table (audit log, runs, and recordings preserved) — retrying once…"
    launch_wardynd
    $healthy && ok "Recovered — wardynd re-seeded its boot keys under the persistent age key. Re-import any PAT secrets (they were encrypted under the lost key)."
  else
    # Fallback: couldn't truncate (psql unavailable). The only other repair is a full
    # volume wipe, which ALSO destroys audit/runs/recordings — gate it behind explicit
    # consent (prompt naming the blast radius; headless requires WARDYN_FORCE_RESET=1).
    warn "Could not clear the secrets table via psql. The only remaining repair is a full volume wipe."
    warn "That DESTROYS the append-only audit log, run history, AND recordings — not just secrets."
    reset_do=false
    if [ "${WARDYN_FORCE_RESET:-}" = 1 ]; then reset_do=true; warn "WARDYN_FORCE_RESET=1 — wiping volumes."
    elif [ -t 0 ] && ask_yn "Wipe ALL local volumes (audit log + runs + recordings + secrets)?" n; then reset_do=true
    else warn "Skipped volume wipe. Fix manually: make stop-host && docker compose -f deploy/compose/docker-compose.yaml down -v && make setup (or set WARDYN_FORCE_RESET=1)."; fi
    if $reset_do; then
      docker compose -f deploy/compose/docker-compose.yaml down -v >/dev/null 2>&1 || true
      ensure_postgres
      launch_wardynd
      $healthy && ok "Recovered — wardynd re-seeded the secret store with the persistent age key (local volumes were wiped)."
    fi
  fi
fi

if $healthy; then
  # The server's Docker runner takes no run until it has limits; on Docker Desktop the server cannot measure
  # its disk (scripts/lib/runner-limits.sh).
  host_runner_limits "$URL"
  # Opt-in SCM credential import. SECURITY/PRIVACY: never copies a private key or
  # PAT without explicit consent (an env flag or an interactive yes; default No).
  # Detects a host GitHub/Azure DevOps PAT (env) and a private ~/.ssh key, and —
  # only when the operator opts in — stores them in Wardyn's ENCRYPTED secret store
  # under the documented convention (git-pat-<host>, ssh-key-<host>, host dots→
  # hyphens). The ssh-key-<host> secret is exactly what onboarding an SSH workspace
  # consumes, so no manual grant is needed for that path.
  scm_pat=""; scm_pat_host=""
  if   [ -n "${GITHUB_PAT:-}" ];       then scm_pat="$GITHUB_PAT";       scm_pat_host="github.com"
  elif [ -n "${GH_TOKEN:-}" ];         then scm_pat="$GH_TOKEN";         scm_pat_host="github.com"
  elif [ -n "${AZURE_DEVOPS_PAT:-}" ]; then scm_pat="$AZURE_DEVOPS_PAT"; scm_pat_host="dev.azure.com"
  elif [ -n "${ADO_PAT:-}" ];          then scm_pat="$ADO_PAT";          scm_pat_host="dev.azure.com"
  fi
  scm_key=""
  for k in "$HOME/.ssh/id_ed25519" "$HOME/.ssh/id_rsa"; do
    [ -f "$k" ] && { scm_key="$k"; break; }
  done
  # Canonical provider hosts to register the SSH key under (the common case is
  # github.com). Override e.g. WARDYN_SCM_SSH_HOSTS="github.com dev.azure.com".
  scm_ssh_hosts="${WARDYN_SCM_SSH_HOSTS:-github.com}"

  # Credential POSTURE detection — presence only, values are NEVER read. These
  # feed recommendations ("you're on rung X, rung Y is safer"), never imports.
  scm_gh_cli=false;    [ -f "$HOME/.config/gh/hosts.yml" ] && scm_gh_cli=true
  scm_cred_helper="$(git config --global credential.helper 2>/dev/null || true)"
  scm_cred_file=false; [ -f "$HOME/.git-credentials" ] && scm_cred_file=true
  scm_netrc=false;     { [ -f "$HOME/.netrc" ] || [ -f "$HOME/.netrc.gpg" ]; } && scm_netrc=true

  # The ladder, most→least safe, honest to Wardyn's real mechanics (brokered =
  # minted per-clone via the git credential helper, stdout-only, never on disk
  # in the sandbox; the SSH lane is the one documented RESIDENT exception).
  scm_any_posture=false
  { $scm_gh_cli || [ -n "$scm_cred_helper" ] || $scm_cred_file || $scm_netrc || [ -n "$scm_pat" ] || [ -n "$scm_key" ]; } && scm_any_posture=true
  if $scm_any_posture && [ -t 0 ] && [ -t 1 ]; then
    hd "Your git credentials — safest path first"
    info "Safest → least safe for agent repo access:"
    info "  1. GitHub App          — Wardyn mints a fresh ≤1h read-scoped token per run; the only rung Wardyn can expire"
    info "  2. Fine-grained PAT    — one repo, Contents: Read-only, short expiry (brokered; you revoke on the provider)"
    info "  3. Read-only deploy key — one repo; held by the run's proxy, which signs the clone and then closes (offer below)"
    info "  4. Classic PAT / gh CLI token — brokered, but your WHOLE account"
    info "  5. Personal id_ed25519/id_rsa — resident private key + full account access (riskiest)"
    if $scm_gh_cli; then
      warn "Found a GitHub CLI login (~/.config/gh/hosts.yml) — a broad account token (rung 4). Wardyn never imports it."
      info "Safer: a fine-grained PAT — github.com/settings/personal-access-tokens/new → Only select repositories →"
      info "Permissions: Contents: Read-only → short expiry. Then: printf %s '<token>' | ./bin/wardyn secret set git-pat-github-com"
    fi
    case "$scm_cred_helper" in
      store*|cache*) warn "git credential.helper='${scm_cred_helper}' keeps loose credentials on this host — Wardyn won't read them; prefer a scoped PAT (rung 2)." ;;
    esac
    $scm_cred_file && warn "~/.git-credentials holds PLAINTEXT credentials — Wardyn won't read it; prefer a scoped PAT (rung 2) and consider deleting the file."
    $scm_netrc && warn "~/.netrc detected (legacy plaintext credentials) — Wardyn won't read it."
    [ -n "$scm_pat" ] && info "Detected a ${scm_pat_host} PAT in the env: if it's fine-grained + repo-scoped you're on rung 2; a classic PAT is rung 4 — prefer re-issuing fine-grained."
  fi

  if [ -n "$scm_pat" ] || [ -n "$scm_key" ]; then
    scm_plan=""
    [ -n "$scm_pat" ] && scm_plan="${scm_plan}    · ${scm_pat_host} PAT (env) → secret git-pat-${scm_pat_host//./-}\n"
    if [ -n "$scm_key" ]; then
      for h in $scm_ssh_hosts; do
        scm_plan="${scm_plan}    · ${scm_key} → secret ssh-key-${h//./-}\n"
      done
    fi

    scm_do=false
    if [ "${WARDYN_IMPORT_SCM:-}" = 1 ]; then
      scm_do=true
    elif [ -t 0 ] && [ -t 1 ]; then
      hd "Import the detected credentials as-is? (the less-safe fallback)"
      printf '%b' "$scm_plan"
      warn "These are copied into Wardyn's ENCRYPTED store on this host."
      # F7: disclose the standing auto-grant BEFORE consent — an imported SSH key is
      # not just stored, it is auto-used by every future SSH workspace clone with no
      # per-run prompt (unlike a per-run grant).
      if [ -n "$scm_key" ]; then
        warn "An imported ssh-key-<host> becomes a STANDING credential: every future SSH workspace"
        warn "clone to that host uses it automatically, with no per-run prompt. The generated deploy"
        warn "key below (rung 3) is the safer alternative to your personal id_ed25519/id_rsa."
      fi
      ask_yn "Import anyway (less safe than rungs 1-3)?" n && scm_do=true
    else
      info "Detected host git credentials — set WARDYN_IMPORT_SCM=1 to import them into Wardyn's secret store (skipped)."
    fi

    if $scm_do; then
      export WARDYN_URL="$URL"
      hd "Importing SCM credentials into Wardyn's secret store"
      if [ -n "$scm_pat" ]; then
        scm_n="git-pat-${scm_pat_host//./-}"
        printf '%s' "$scm_pat" | ./bin/wardyn secret set "$scm_n" >/dev/null 2>&1 \
          && ok "stored ${scm_n}" || warn "could not store ${scm_n}"
      fi
      if [ -n "$scm_key" ]; then
        # Refuse a passphrase-protected key: agents run ssh non-interactively, so an
        # encrypted key would hang the clone. `ssh-keygen -y -P ""` fails on one
        # (covers classic-PEM and OpenSSH-v1 formats; a text grep would not).
        if ssh-keygen -y -P "" -f "$scm_key" >/dev/null 2>&1; then
          for h in $scm_ssh_hosts; do
            scm_n="ssh-key-${h//./-}"
            ./bin/wardyn secret set "$scm_n" < "$scm_key" >/dev/null 2>&1 \
              && ok "stored ${scm_n} (from ${scm_key})" || warn "could not store ${scm_n}"
          done
        else
          warn "${scm_key} looks passphrase-protected — skipped (agents clone non-interactively; an encrypted key would hang). Use an unencrypted deploy key."
        fi
      fi
      info "Reference a git-pat-<host> secret from an SCM grant (New Run wizard or a stored policy). Onboarding an SSH workspace consumes ssh-key-<host> automatically."
      [ -n "$scm_key" ] && warn "An SSH identity now lives in Wardyn's encrypted store on this host (the store's age key persists across restarts)."
    fi
  fi

  # Rung 3 assist: generate a scoped read-only deploy key. Strictly safer than
  # importing a personal identity — the private half goes straight from
  # ssh-keygen into Wardyn's encrypted store (shredded from disk here), and
  # losing it loses ONE repo, not an account. Headless: WARDYN_GEN_DEPLOY_KEY=1
  # (+ optional WARDYN_DEPLOY_KEY_HOST, default github.com).
  gen_key=false
  if [ "${WARDYN_GEN_DEPLOY_KEY:-}" = 1 ]; then gen_key=true
  elif [ -t 0 ] && [ -t 1 ]; then
    ask_yn "Generate a read-only DEPLOY key for one repo (rung 3 — recommended over importing a personal key)?" n && gen_key=true
  fi
  if $gen_key; then
    gen_host="${WARDYN_DEPLOY_KEY_HOST:-github.com}"
    gen_tmp="$(mktemp -d)"
    if ssh-keygen -t ed25519 -N "" -C "wardyn-deploy-${gen_host}" -f "$gen_tmp/key" >/dev/null 2>&1; then
      gen_n="ssh-key-${gen_host//./-}"
      export WARDYN_URL="$URL"
      if ./bin/wardyn secret set "$gen_n" < "$gen_tmp/key" >/dev/null 2>&1; then
        ok "generated + stored ${gen_n} (the private half lives ONLY in Wardyn's encrypted store)"
        info "Paste this PUBLIC key as a read-only deploy key — repo → Settings → Deploy keys →"
        info "Add deploy key — and leave 'Allow write access' UNCHECKED:"
        say ""
        say "    $(cat "$gen_tmp/key.pub")"
        say ""
        # Honest ceiling: Wardyn's ssh-key-<host> slot is per-HOST while a GitHub
        # deploy key authenticates per-REPO — one generated key serves exactly the
        # repo you register it on. Several repos ⇒ fine-grained PAT (rung 2).
        info "Note: Wardyn's SSH slot is per-host and a deploy key is per-repo — this key clones exactly the"
        info "one repo you register it on. Working across several repos? Use a fine-grained PAT (rung 2)."
      else
        warn "could not store ${gen_n} — is wardynd healthy? (nothing was written)"
      fi
    else
      warn "ssh-keygen failed — no key generated."
    fi
    shred -u "$gen_tmp/key" 2>/dev/null || rm -f "$gen_tmp/key"
    rm -rf "$gen_tmp"
  fi
  unset scm_pat scm_pat_host scm_key scm_ssh_hosts scm_plan scm_do scm_n h k \
        scm_gh_cli scm_cred_helper scm_cred_file scm_netrc scm_any_posture \
        gen_key gen_host gen_tmp gen_n 2>/dev/null || true

  hd "Wardyn is up (host mode) — your terminal is free"
  ok "UI     ${URL}   (opening in your browser)"
  ok "PID    ${WPID}   (${PIDFILE})"
  ok "Logs   ${LOGFILE}   (tail -f to watch)"
  ok "Stop   make stop-host   (or: kill ${WPID})"

  # Non-silent recap of the two warn-and-continue paths above that only bite on the
  # FIRST run (missing agent image => "no such image"; no age key => secrets lost on
  # restart). wardynd started fine, so these were easy to miss mid-scroll — name the
  # consequence and the exact fix here at the end where the operator will see it.
  if [ "${AGENT_IMAGE_WARN:-0}" = "1" ]; then
    warn "agent image build failed — first runs will fail with 'no such image'; run: make agent-images"
  fi
  if [ "${AGE_KEY_WARN:-0}" = "1" ]; then
    warn "no persistent age key — stored secrets won't survive a restart; run: make setup (or add WARDYN_AGE_KEY=… to ${AGE_ENV})"
  fi
  # Open the UI LAST — every interactive prompt above is done, so the browser
  # never steals focus while the terminal is still waiting on an answer.
  # Backgrounded: wslview can BLOCK indefinitely in headless/scripted runs (no
  # Windows interop to hand off to), and a browser nicety must never hold the
  # installer's exit. WARDYN_UP_NO_BROWSER=1 skips it (same env as up.sh).
  if [ "${WARDYN_UP_NO_BROWSER:-0}" != "1" ]; then
    { { command -v wslview  >/dev/null 2>&1 && wslview  "$URL"; } \
      || { command -v explorer.exe >/dev/null 2>&1 && explorer.exe "$URL"; } \
      || { command -v xdg-open >/dev/null 2>&1 && xdg-open "$URL"; } || true; } >/dev/null 2>&1 9>&- &
  fi
else
  finish_unhealthy_launch "$PIDFILE" "$WPID" "$LOGFILE"
  # Same non-silent recap as the healthy branch above — wardynd failing to come up
  # doesn't mean these two earlier warn-and-continue paths are moot; they're still
  # worth naming here since this is the last thing the operator reads.
  if [ "${AGENT_IMAGE_WARN:-0}" = "1" ]; then
    warn "agent image build failed — first runs will fail with 'no such image'; run: make agent-images"
  fi
  if [ "${AGE_KEY_WARN:-0}" = "1" ]; then
    warn "no persistent age key — stored secrets won't survive a restart; run: make setup (or add WARDYN_AGE_KEY=… to ${AGE_ENV})"
  fi
  if grep -q 'no identity matched any of the recipients' "$LOGFILE" 2>/dev/null; then
    warn ""
    warn "^ Still can't decrypt the secret store even after an automatic reset — something is"
    warn "  holding stale data, or the persistent key in ${AGE_ENV:-deploy/compose/.env} is wrong."
    warn "  Preferred (keeps audit/runs/recordings): make stop-host && docker compose -f deploy/compose/docker-compose.yaml exec -T postgres psql -U wardyn -d wardyn -c 'TRUNCATE secrets;' && make setup"
    warn "  Full reset (also wipes audit log + runs + recordings): make stop-host && docker compose -f deploy/compose/docker-compose.yaml down -v && make setup"
  fi
  exit 1
fi
