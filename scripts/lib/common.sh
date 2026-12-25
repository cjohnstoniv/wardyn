# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# scripts/lib/common.sh — small shell helpers shared across scripts/*.sh.
#
# wait_healthy/wait_down cover the plain "poll /healthz in a loop" shape used
# by e2e-backend.sh and run-e2e-live.sh.
# Scripts with extra gating on top of the plain poll (up.sh's docker-inspect
# container health, demo.sh's compose-health check, test-drive.sh's stack
# health) keep their own bespoke loop — those are not the same shape.
#
# log/warn/die are the ANSI-colored console helpers used by most scripts/*.sh.
# A caller whose tag differs from the "==>" default (e.g. a script that wants
# its lines prefixed "[e2e]") sets WARDYN_LOG_TAG before sourcing this file
# instead of re-declaring the functions — one place to fix a log line, not one
# per script. A caller whose STREAM or exit behavior differs (die() that must
# also run a teardown hook first) still keeps its own local override, defined
# AFTER sourcing this file so bash lets the later definition win.

# wait_healthy URL [TRIES] [SLEEP_SECS] [PID] — poll URL/healthz until it answers
# (curl -fsS), sleeping SLEEP_SECS (default 1) between up to TRIES (default 60)
# attempts. Returns 1 on timeout. With PID (the server this script started),
# returns 2 as soon as PID has exited, and an answer counts only while PID still
# runs. A server handed a port another process took first exits on its bind
# error, but only once it gets that far: until then the other process's answer
# passes, so a caller checks PID again after its own first calls (e2e-backend.sh).
#
# -m 3 is what makes the TRIES budget mean anything: a peer that ACCEPTS the
# connection and then never replies (a daemon wedged mid-boot, a stale WSL2 NAT
# mapping) blocks an unbounded curl indefinitely, so the loop never reaches its
# second attempt and the advertised ceiling is not a ceiling. Pinned by
# scripts/test-up-probes.sh.
wait_healthy() {
  local url="$1" tries="${2:-60}" slp="${3:-1}" pid="${4:-}"
  for _ in $(seq 1 "${tries}"); do
    [[ -z "${pid}" ]] || kill -0 "${pid}" 2>/dev/null || return 2
    if curl -fsS -m 3 "${url}/healthz" >/dev/null 2>&1; then
      [[ -z "${pid}" ]] || kill -0 "${pid}" 2>/dev/null || return 2
      return 0
    fi
    sleep "${slp}"
  done
  return 1
}

# wait_down URL [TRIES] [SLEEP_SECS] — poll until URL/healthz stops answering.
# Returns 1 on timeout (still answering). Same -m 3 bound as wait_healthy, and
# for the same reason: a stalled-but-accepting peer is exactly the shape a
# teardown leaves behind.
wait_down() {
  local url="$1" tries="${2:-30}" slp="${3:-1}"
  for _ in $(seq 1 "${tries}"); do
    curl -fsS -m 3 "${url}/healthz" >/dev/null 2>&1 || return 0
    sleep "${slp}"
  done
  return 1
}

# pick_free_port [TAKEN...] — ask the OS for a free TCP port and print it, never
# one of the TAKEN ports. Binds "" (all interfaces), the same address wardynd
# listens on for `:PORT` — a port held only on another address would otherwise
# pass this probe and then fail to bind. Bind then immediately close, so nothing
# holds the port afterwards: another process can take it before the caller
# binds it, and a second pick can return the same port while the first is still
# unbound. Pass the ports already picked for this run as TAKEN, so two
# consumers are never handed one port. A caller that binds a picked port must
# turn a lost race into a retry: a port-forward that can choose its own port
# lets it (port_forward); a server it starts is waited on with its pid
# (wait_healthy) and started again on new ports when it exits (run-ui-e2e.sh's
# repick_lane_ports). Requires python3, already relied on elsewhere under scripts/.
pick_free_port() {
  python3 -c 'import socket, sys
taken, held = set(sys.argv[1:]), []
while True:
    s = socket.socket()
    s.bind(("", 0))
    port = str(s.getsockname()[1])
    if port not in taken:
        break
    held.append(s)  # kept bound, so the next bind cannot return it
print(port)' "$@"
}

# port_forward PID_VAR PORT_VAR LOG ARGS... — run `kubectl ARGS` in the background:
# a port-forward whose local port is left empty (":8091"), so kubectl binds a port
# of its own choosing before it prints "Forwarding from 127.0.0.1:N". Waits up to
# 10 s for that line, then sets PID_VAR to kubectl's pid and PORT_VAR to N.
# Returns 1 when kubectl exits or names no port in time. No port is picked first,
# so none is left free for another process to take.
port_forward() {
  local pid_var="$1" port_var="$2" log="$3" pid port=""
  shift 3
  kubectl "$@" >"${log}" 2>&1 &
  pid=$!
  printf -v "${pid_var}" '%s' "${pid}"
  for _ in $(seq 1 50); do
    port="$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "${log}" | sed -n 1p)"
    [[ -z "${port}" ]] || break
    kill -0 "${pid}" 2>/dev/null || break
    sleep 0.2
  done
  printf -v "${port_var}" '%s' "${port}"
  [[ -n "${port}" ]]
}

WARDYN_LOG_TAG="${WARDYN_LOG_TAG:-==>}"
log()  { printf '\033[1;34m%s\033[0m %s\n' "${WARDYN_LOG_TAG}" "$*"; }
warn() { printf '\033[1;33m[warn]\033[0m %s\n' "$*"; }
die()  { printf '\033[1;31m[error]\033[0m %s\n' "$*" >&2; exit 1; }

# skip_lane MSG — the shared way an opt-in lane script exits when its own gate
# variable is unset or nothing is there to run against: prints MSG and exits
# 77 (the reserved "skipped" code: automake's test-driver convention, also
# what `go test -run` reserves for a filtered-out run), never 0. A CI step
# that greps a log for a skip message breaks the moment the message is
# reworded; asserting `rc != 77` does not (#463).
skip_lane() { printf '%s\n' "$1"; exit 77; }

# retry CMD... — run CMD up to three times, 5 s then 10 s apart. For a single
# network read (an image pull, a release API read) that one registry or API
# blip fails, so the blip costs a wait instead of a red attempt 1.
retry() {
  local i
  for i in 1 2 3; do
    "$@" && return 0
    [[ "$i" -lt 3 ]] || return 1
    warn "attempt ${i} of 3 failed, retrying in $((i * 5)) s: $*"
    sleep $((i * 5))
  done
}

# image_missing IMAGE_REF — true (0) if IMAGE_REF is not present locally. The
# build-if-missing scripts differ in build command, failure handling and log
# text on purpose; only this predicate is shared.
image_missing() { ! docker image inspect "$1" >/dev/null 2>&1; }

# ensure_image IMAGE_REF — make IMAGE_REF present locally, so the caller can run
# it with `--pull=never` and resolve NOTHING at run time. That is what makes a
# digest pin bind: an unpinned `docker run` re-resolves its tag against the
# registry on every invocation, and a pinned one still fetches on first use.
# Non-zero if the image is still absent afterwards — the caller decides what an
# unobtainable image means. Progress goes to STDERR because the callers capture
# the container's stdout as data (scripts/up.sh's wardynd_probe).
ensure_image() {
  image_missing "$1" || return 0
  printf '\033[1;34m==>\033[0m pulling %s (first use)\n' "$1" >&2
  # docker reports a failed acquisition ONLY on stderr; discarding it is how a
  # missing probe image reaches a call site as a bare HTTP 000 it then blames
  # the daemon for. `-q`'s digest goes to stderr too, so the caller's captured
  # STDOUT stays the container's own output and nothing else.
  docker pull -q "$1" >&2 || true
  ! image_missing "$1"
}

# clone_present CTR DIR — true iff a `git clone` actually landed in DIR inside
# container CTR. Checks DIR/.git specifically: agent-run-lib.sh's clone_one()
# unconditionally `mkdir -p`'s DIR before attempting the clone, so a bare
# `test -d DIR` is true even when the clone failed (egress denied, broker
# rejected, etc.) — that false positive is what test-drive.sh's section 1 was
# reporting as a green "clone dir exists".
clone_present() { docker exec "$1" test -d "$2/.git" >/dev/null 2>&1; }

# license_scope_files — the SINGLE source of truth for which tracked files must
# carry the SPDX/copyright header, used by scripts/license-headers.sh in both
# its gate and its --fix mode. Excludes generated
# (*.gen.go/_gen.go/zz_generated), vendored (ui/node_modules, ui/dist, and the
# asciinema-player copy under ui/e2e/demo/assets/player/ whose sibling NOTICE
# carries its upstream attribution), and the MIT-origin shadcn primitives
# (ui/src/app/components/ui/). Run from the repo
# root (both callers `cd` there first). Emits one path per line.
#
# `*.sh` is in scope: shell is where the setup/gate/e2e logic lives, so an
# Apache-2.0 repo that skipped it left its largest first-party scripts unmarked.
# YAML/Dockerfiles/.mjs remain out — widen here, not in a second list.
license_scope_files() {
  git ls-files '*.go' '*.ts' '*.tsx' '*.css' '*.sh' \
    | grep -vE '^ui/(node_modules|dist)/' \
    | grep -vE '\.gen\.go$|_gen\.go$|zz_generated' \
    | grep -vE '^ui/src/app/components/ui/' \
    | grep -vE '^ui/e2e/demo/assets/player/'
}

# os_kind -> windows | wsl | linux | darwin | unknown. The single source of
# truth for host detection in shell (up.sh's tier/browser hints, setup.sh's
# WSL/native-Windows guard); it matches internal/setup/detect.go's "microsoft"
# /proc/version marker, so shell and Go agree on what WSL is.
os_kind() {
  _ok_u=$(uname -s 2>/dev/null || echo unknown)
  _ok_proc=""
  [ -r /proc/version ] && _ok_proc=$(cat /proc/version 2>/dev/null || true)
  # WSL must be checked before the generic Linux case: WSL's own `uname -s`
  # reports "Linux".
  case "${_ok_proc}" in *[Mm]icrosoft*) echo wsl; return ;; esac
  if [ -n "${WSL_DISTRO_NAME:-}" ]; then echo wsl; return; fi
  case "${_ok_u}" in
    MINGW*|MSYS*|CYGWIN*) echo windows; return ;;
  esac
  if [ "${OS:-}" = "Windows_NT" ]; then echo windows; return; fi
  case "${_ok_u}" in
    Linux)  echo linux ;;
    Darwin) echo darwin ;;
    *)      echo unknown ;;
  esac
}

# wardyn_pick_docker_host — export the same daemon preference as
# scripts/setup.sh's pick_daemon: honor an explicit DOCKER_HOST, else the
# dedicated tier-capable native dockerd if present, else the default socket.
# Provisioners (up.sh pg) and consumers (e2e-backend.sh, run-ui-e2e.sh) must
# agree on the daemon, or `docker exec wardyn-test-pg` hits a different store
# than the one that created the container (real failure on dual-daemon boxes).
#
# It also derives WARDYN_DOCKER_SOCK — the host socket the compose wardynd
# bind-mounts and DRIVES — from the chosen DOCKER_HOST when unset. Without this,
# a dual-daemon box operates the stack on the native daemon yet mounts the
# default /var/run/docker.sock into wardynd, so the UI silently collapses to
# Fence (runsc/kata invisible). This runs even when DOCKER_HOST was pre-set, so
# `export DOCKER_HOST=...` alone is enough. (scripts/ci-run.sh relied on its own
# copy of this derivation; now it inherits this one.)
#
# Rancher Desktop: its daemon runs INSIDE a VM and its host-side context endpoint
# is ~/.rd/docker.sock, which the daemon CANNOT bind-mount ("operation not
# supported") — the working mount is /var/run/docker.sock INSIDE the VM. So both
# when DOCKER_HOST points at that host socket AND when it is unset (we peek at the
# active docker context to detect Rancher), WARDYN_DOCKER_SOCK is forced to the
# in-VM path. We deliberately do NOT rewrite DOCKER_HOST from the context — the
# CLI already resolves it — so Docker Desktop / native hosts are unaffected (unset
# DOCKER_HOST => WARDYN_DOCKER_SOCK left unset => compose's /var/run/docker.sock
# default, unchanged).
wardyn_pick_docker_host() {
  if [ -z "${DOCKER_HOST:-}" ]; then
    for _wpd_s in /run/wardyn-docker.sock /var/run/wardyn-docker.sock; do
      [ -S "${_wpd_s}" ] && { DOCKER_HOST="unix://${_wpd_s}"; export DOCKER_HOST; break; }
    done
    unset _wpd_s
  fi
  if [ -z "${WARDYN_DOCKER_SOCK:-}" ]; then
    _wpd_sock=""
    case "${DOCKER_HOST:-}" in
      unix://*) _wpd_sock="${DOCKER_HOST#unix://}" ;;
      "")
        # DOCKER_HOST unset: the CLI resolves the daemon via the active context.
        # Peek at it ONLY to detect an engine whose host socket is not
        # bind-mountable; otherwise leave WARDYN_DOCKER_SOCK unset (compose default).
        if command -v docker >/dev/null 2>&1; then
          _wpd_ep="$(docker context inspect -f '{{ .Endpoints.docker.Host }}' 2>/dev/null || true)"
          case "${_wpd_ep}" in
            *".rd/docker.sock") _wpd_sock="/var/run/docker.sock" ;;  # Rancher Desktop (in-VM path)
            *".colima/"*"/docker.sock") _wpd_sock="/var/run/docker.sock" ;;  # Colima (in-VM path, same shape)
          esac
          unset _wpd_ep
        fi
        ;;
    esac
    # Rancher Desktop / Colima remap for an explicit DOCKER_HOST=unix://…/{.rd,.colima}/…/docker.sock.
    case "${_wpd_sock}" in
      *".rd/docker.sock") _wpd_sock="/var/run/docker.sock" ;;
      *".colima/"*"/docker.sock") _wpd_sock="/var/run/docker.sock" ;;
    esac
    [ -n "${_wpd_sock}" ] && export WARDYN_DOCKER_SOCK="${_wpd_sock}"
    unset _wpd_sock
  fi
  return 0
}

# The desktop tier's wardynd when nothing names one: the release this tree is, never the moving :latest.
# scripts/release-commit.sh bumps it.
# shellcheck disable=SC2034 # read by deploy/desktop/install.sh and wardyn-desktop.sh
WARDYN_RELEASE_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.12.1

# wardyn_mint_age_key IMAGE FILE — mint the secret-store key with IMAGE into FILE (0600) if nothing is there.
# Two runs can overlap, and a key that was replaced takes every secret sealed under it along. So the key is
# written whole beside FILE and linked to that name, which fails on any file or link already there.
# 0: FILE holds a key, this run's or the other's: read it from FILE. 1: IMAGE printed no key. 2: FILE is in the
# way or cannot be written, and the reason is printed.
wardyn_mint_age_key() {
  local key tmp="" err=""
  key="$(docker run --rm "$1" -gen-age-key 2>/dev/null | grep -E '^AGE-SECRET-KEY-' | head -1 || true)"
  # Into a directory ln would link inside it. mktemp makes the file 0600.
  if [ -n "${key}" ] && [ ! -d "$2" ]; then
    if tmp="$(mktemp "$2.tmp.XXXXXX")" && printf '%s\n' "${key}" >"${tmp}"; then err="$(ln "${tmp}" "$2" 2>&1)" || true; fi
    [ -z "${tmp}" ] || rm -f "${tmp}"
  fi
  if [ -f "$2" ] && [ -s "$2" ]; then return 0; fi
  [ -n "${key}" ] || return 1
  echo "No key was saved: $2 holds none, and nothing already there is replaced${err:+ (${err})}. If this device never had a key there, remove what is there and run this again." >&2
  return 2
}

# env_get FILE KEY — the last uncommented KEY= value in FILE ("" when absent), as docker compose reads it: the line may
# be indented, follow `export`, or put spaces or a colon where the = is, and the value loses its surrounding spaces, a
# trailing ` # comment` and one pair of quotes. install.sh, which cannot source this file, holds the same reader and
# names its limits; change both. An absent key is "" and status 0: callers assign from this under `set -e`.
env_get() {
  [ -f "$1" ] || return 0
  { sed -n "s/^[[:space:]]*\\(export[[:space:]][[:space:]]*\\)\\{0,1\\}$2[[:space:]]*[=:]//p" "$1" 2>/dev/null || true; } | tail -n 1 \
    | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' \
          -e 't clr' -e ':clr' \
          -e '/^["'\'']/{' \
          -e   's/^\(["'\'']\)\(.*\)\1[[:space:]][[:space:]]*#.*$/\2/' \
          -e   't done' \
          -e   's/^\(["'\'']\)\(.*\)\1$/\2/' \
          -e   'b done' \
          -e '}' \
          -e 's/[[:space:]][[:space:]]*#.*$//' \
          -e ':done' \
          -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//'
}

# env_age_key FILE — the WARDYN_AGE_KEY that FILE sets, or "" when no line sets one. Returns 1 when a line sets a value
# that does not read as an age key, or FILE cannot be read. A caller stops on that and never writes a key of its own:
# the value may be the only copy of the key every stored secret is sealed under.
env_age_key() {
  [ -e "$1" ] || return 0
  [ -r "$1" ] || return 1
  _eak=$(env_get "$1" WARDYN_AGE_KEY)
  case "${_eak}" in
    *[!0-9A-Za-z-]*) ;;
    AGE-SECRET-KEY-?*) printf '%s\n' "${_eak}"; return 0 ;;
  esac
  # Every uncommented mention, whatever stands before the name, except one that sets nothing.
  _eak=$(sed -nE 's/^([^#]*[^#A-Za-z0-9_])?WARDYN_AGE_KEY[[:space:]]*[=:]//p' "$1" \
    | grep -vE "^[[:space:]]*(\"\"|'')?[[:space:]]*(#.*)?\$" || true)
  [ -z "${_eak}" ]
}

# env_set FILE KEY VALUE — idempotently set KEY=VALUE, replacing an existing
# uncommented line or appending. Plain awk (no sed -i) so it behaves the same
# under GNU and BSD userlands.
#
# MODE-PRESERVING on the replace path. The rewrite is awk-to-a-tmp-then-mv, and
# a tmp created fresh by the redirect is born under the caller's umask (0644 on
# a stock host) — so the mv replaced a 0600 target with a world-readable file.
# up.sh chmods deploy/compose/.env 600 four separate times because it holds
# WARDYN_AGE_KEY and WARDYN_ADMIN_TOKEN, but its post-boot policy re-pick calls
# env_set AFTER the last of them, and deploy/ deploy/compose are both 0755: the
# secret-store master key and the admin token ended up readable by every local
# user on the box. Seeding the tmp with `cp -p` copies the target's own mode
# across BEFORE the redirect truncates it (a redirect to an existing file keeps
# its mode), which fixes the primitive rather than the one call site that
# happened to be found — all ~15 callers are covered, up.sh's and setup.sh's
# alike. Pinned by scripts/test-up-policy.sh.
#
# The tmp is a new file from mktemp (0600), never the fixed name FILE.tmp: a
# leftover or planted FILE.tmp symlink was followed by `cp -p` and `>`, and the
# mv then made the link FILE, with the secrets written to its target.
#
# awk gets the value through its environment, never as an argument: `ps` shows every local user the arguments.
env_set() {
  _es_file=$1; _es_key=$2; _es_val=$3
  if [ -f "${_es_file}" ] && grep -qE "^${_es_key}=" "${_es_file}"; then
    _es_tmp=$(mktemp "${_es_file}.XXXXXX") || die "could not create a temporary file beside ${_es_file}"
    cp -p "${_es_file}" "${_es_tmp}" \
      && _ES_KEY="${_es_key}=" _ES_LINE="${_es_key}=${_es_val}" \
        awk 'index($0,ENVIRON["_ES_KEY"])==1{print ENVIRON["_ES_LINE"]; next}{print}' "${_es_file}" > "${_es_tmp}" \
      || { rm -f "${_es_tmp}"; die "could not rewrite ${_es_file}"; }
    mv "${_es_tmp}" "${_es_file}"
  else
    # A last line with no newline would take the new setting onto its end.
    if [ -s "${_es_file}" ] && [ -n "$(tail -c 1 "${_es_file}")" ]; then echo >> "${_es_file}"; fi
    printf '%s=%s\n' "${_es_key}" "${_es_val}" >> "${_es_file}"
  fi
}

# wardyn_setup_lock — one setup or reset at a time for this user: every checkout shares the same Docker objects and
# ~/.wardyn. It is flock(2) on fd 9, which the kernel drops when the last process holding the descriptor ends, so a
# crash leaves nothing to clear. macOS has no flock(1), so its perl takes the same lock; with neither there is no lock.
# Held across `exec` (same PID). Start anything that outlives the caller with `9>&-`, or it keeps the lock.
wardyn_setup_lock() {
  [ "${WARDYN_SETUP_LOCK_PID:-}" != "$$" ] || return 0
  if ! command -v flock >/dev/null 2>&1 && ! command -v perl >/dev/null 2>&1; then
    warn "No lock is available here (neither flock nor perl), so do not run another setup or reset until this one ends."
    export WARDYN_SETUP_LOCK_PID="$$"
    return 0
  fi
  _wsl_file="${HOME}/.wardyn/setup.lock"
  # A lock file a `sudo` run left owned by root can only be read, which flock(2) accepts on a local disk.
  [ -e "${_wsl_file}" ] || { mkdir -p "${HOME}/.wardyn" && : >> "${_wsl_file}"; } 2>/dev/null || true
  [ -r "${_wsl_file}" ] \
    || die "cannot open ${_wsl_file}: your account may not create or read it. A run under sudo can leave it, or its folder, owned by root. Give it back to your account, then run this again."
  # Opened for writing too where allowed: on NFS and CIFS an exclusive lock needs it.
  if [ -w "${_wsl_file}" ]; then exec 9<>"${_wsl_file}"; else exec 9<"${_wsl_file}"; fi
  _wsl_rc=0
  if command -v flock >/dev/null 2>&1; then
    flock -n 9 || _wsl_rc=$?
  else
    perl -e 'use Fcntl ":flock"; open(L, "<&=", 9) or exit 2; flock(L, LOCK_EX | LOCK_NB) or exit($!{EWOULDBLOCK} ? 1 : 2)' || _wsl_rc=$?
  fi
  case "${_wsl_rc}" in
    0) ;;
    1) die "could not take ${_wsl_file}: another Wardyn setup or reset is running. Wait for it to finish, then run this again." ;;
    *) die "could not lock ${_wsl_file}: the lock command failed (exit ${_wsl_rc}). Check that your account can write the file and that its disk supports file locks, then run this again." ;;
  esac
  export WARDYN_SETUP_LOCK_PID="$$"
}

# wardyn_ffmpeg — the ONE ffmpeg the demo pipeline uses, printed on stdout.
# Returns 1 (printing nothing) when none is installed; each caller decides
# whether that is fatal, exactly as its own copy did.
#
#   WARDYN_DEMO_FFMPEG  ->  ffmpeg.exe on PATH  ->  winget's Gyan.FFmpeg
#
# gdigrab is a Windows capture device, so the recorder needs the WINDOWS build,
# and winget's Gyan.FFmpeg is a zip package: it appends to the WINDOWS PATH,
# which a WSL shell only inherits at startup — so a freshly-installed ffmpeg
# stays invisible here until you open a new shell. Resolve it directly rather
# than making that the operator's problem. WARDYN_DEMO_FFMPEG overrides
# everything; it is how a Linux ffmpeg is pressed into service on nights when
# the ffmpeg.exe interop socket is flapping.
#
# record-demo.sh, verify-demo-take.sh and take-chain.sh each carried their own
# copy of this ladder and verify's had DRIFTED: it ignored WARDYN_DEMO_FFMPEG
# outright, so the override that ENCODED a take was not the binary that then
# probed the artifact for its audio track and resolution.
wardyn_ffmpeg() {
  if [ -n "${WARDYN_DEMO_FFMPEG:-}" ]; then printf '%s' "${WARDYN_DEMO_FFMPEG}"; return 0; fi
  if command -v ffmpeg.exe >/dev/null 2>&1; then command -v ffmpeg.exe; return 0; fi
  local p
  for p in /mnt/c/Users/*/AppData/Local/Microsoft/WinGet/Packages/Gyan.FFmpeg_*/ffmpeg-*/bin/ffmpeg.exe; do
    [ -f "${p}" ] && { printf '%s' "${p}"; return 0; }
  done
  return 1
}
