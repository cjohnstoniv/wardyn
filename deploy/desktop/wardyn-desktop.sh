#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# wardyn-desktop.sh — what com.wardyn.daemon.plist actually runs. Brings the
# desktop-tier compose stack (deploy/desktop/docker-compose.yaml, which
# `include:`s deploy/compose/docker-compose.yaml unmodified) up from the
# MDM-managed envelope at /etc/wardyn, idempotently. Safe to run repeatedly — the plist
# fires this on load and on a StartInterval tick, the same "re-assert, don't
# assume" posture MDM itself uses for the files it owns.
#
# It is deliberately NOT the installer: it creates no directory and never
# replaces an age.key. That is install.sh's job, once, on first setup — see
# docs/DESKTOP.md "The MDM file table". The one exception is the mint install.sh
# could not finish and left marked as pending: `up` retries it.
#
# Usage: wardyn-desktop.sh [up|down [--purge]]
#
#   up              bring the stack up (default; what the timer fires)
#   down            stop it, keeping ALL data
#   down --purge    stop it and DESTROY the Postgres volume — every run, every
#                   recording, the whole append-only audit log. Irreversible.
#                   It does NOT touch /etc/wardyn/age.key: that is the installer's
#                   to mint and the uninstaller's to remove, and deleting it
#                   orphans every secret stored on this device forever.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../../scripts/lib/common.sh
# shellcheck disable=SC1091 # source= above is relative to this file, not resolvable from CWD
. "${REPO_ROOT}/scripts/lib/common.sh"  # log/warn/die, wait_healthy, wardyn_pick_docker_host

# `up` was the only subcommand, while the LaunchDaemon re-asserts every 300s.
# That left NO way to stop the stack — which uninstall, rollback (which must
# reach a stopped daemon before starting an older one against a
# migrated-forward DB), an offline-lane test, and `wardynd -rotate-age-key`
# (which requires a stopped daemon and enforces nothing) all need.
SUBCOMMAND="${1:-up}"
PURGE=0
case "${SUBCOMMAND}" in
  up) ;;
  down)
    case "${2:-}" in
      "") ;;
      --purge) PURGE=1 ;;
      *) die "wardyn-desktop.sh: unknown flag '$2' for down (only --purge is supported)" ;;
    esac
    ;;
  *) die "wardyn-desktop.sh: unknown subcommand '${SUBCOMMAND}' (up | down [--purge])" ;;
esac

# /etc/wardyn in production. Overridable because this script already EXPORTS
# WARDYN_MANAGED_DIR for the included compose file to mount — reading the same
# variable it exports makes the two consistent, and lets the envelope be
# exercised end-to-end (a wrapper-driven `up`, which is what the timer actually
# runs) without writing to /etc on a test box. The LaunchDaemon and the systemd
# unit set no such variable, so production is unchanged.
MANAGED_DIR="${WARDYN_MANAGED_DIR:-/etc/wardyn}"
ENV_FILE="${MANAGED_DIR}/wardyn.env"
SECRET_FILE="${MANAGED_DIR}/secret.env"
AGE_FILE="${MANAGED_DIR}/age.key"
SITE_CONFIG="${MANAGED_DIR}/site-config.json"
MINT_PENDING="${MANAGED_DIR}/age.key.pending"  # install.sh's: the image its unfinished mint used

[ -f "${ENV_FILE}" ] || die "wardyn-desktop.sh: ${ENV_FILE} not found — MDM has not delivered the envelope yet (docs/DESKTOP.md)"
# Only install.sh's own marker allows a mint here: a key lost any other way must not be replaced unasked.
{ [ -f "${AGE_FILE}" ] && [ -s "${AGE_FILE}" ]; } || { [ "${SUBCOMMAND}" = up ] && [ -f "${MINT_PENDING}" ]; } \
  || die "wardyn-desktop.sh: ${AGE_FILE} not found or empty — run install.sh first (it mints the per-device key; MDM must never supply this one)"

# refuse_shared_parents PATH FILE holds every directory on the way to PATH, through any symlink among them, to one
# rule: owned by root or this uid, and written by no other account unless sticky (there, only an entry's owner can
# replace it). FILE is the envelope file being judged, for the message.
refuse_shared_parents() {
  local d="$1" next own st perm
  case "${d}" in /*) ;; *) d="${PWD}/${d}" ;; esac
  while [ "${d}" != / ]; do
    d="$(dirname "${d}")"
    if [ -L "${d}" ]; then
      own="$(stat -c '%u' "${d}" 2>/dev/null || stat -f '%u' "${d}" 2>/dev/null || true)"
      case "${own}" in
        0|"$(id -u)") ;;
        *) die "wardyn-desktop.sh: $2 is reached through ${d}, a symlink owned by uid ${own:-unknown}, so that account could replace the file. Keep the file behind directories only root can write, then re-run." ;;
      esac
      next="$(readlink "${d}")" || die "wardyn-desktop.sh: cannot read the symlink ${d}"
      case "${next}" in /*) ;; *) next="$(dirname "${d}")/${next}" ;; esac
      refuse_shared_parents "${next}" "$2"
    fi
    # BSD's %Lp alone drops the sticky bit.
    st="$(stat -L -c '%a %u' "${d}" 2>/dev/null || stat -L -f '%Mp%Lp %u' "${d}" 2>/dev/null || true)"
    [ -n "${st}" ] || die "wardyn-desktop.sh: cannot stat ${d}, a directory above $2, so its mode and owner are unknown"
    perm=$(( 8#${st%% *} ))
    case "${st##* }" in 0|"$(id -u)") own=ok ;; *) own="" ;; esac
    if [ -z "${own}" ] || { [ $(( perm & 0022 )) -ne 0 ] && [ $(( perm & 01000 )) -eq 0 ]; }; then
      die "wardyn-desktop.sh: $2 is reached through ${d}, a directory owned by uid ${st##* } or group/world-writable (mode ${st%% *}), so another account could replace the file. Keep the file behind directories only root can write, then re-run."
    fi
  done
}

# The MDM-shipped envelope files decide what this root process runs: the
# images and socket in wardyn.env, the run ceiling in policy.json, the network
# facts site-config.json applies as admin. docs/DESKTOP.md's MDM file table
# ships them root-owned 0644; one another account can write is refused, the
# same owner and write rule secret.env gets below (readable is fine for these).
refuse_shared_write() { # FILE
  local st perm own cur="$1" next hops=0
  # Every hop of a link chain must itself be owned by this uid and sit in a directory no other account can write,
  # as the file it finally names must be.
  while [ -L "${cur}" ]; do
    hops=$((hops + 1))
    [ "${hops}" -le 8 ] || die "wardyn-desktop.sh: $1 is a chain of more than 8 symlinks. Ship the file from MDM as a regular file, then re-run."
    own="$(stat -c '%u' "${cur}" 2>/dev/null || stat -f '%u' "${cur}" 2>/dev/null || true)"
    [ "${own}" = "$(id -u)" ] || die "wardyn-desktop.sh: ${cur} is a symlink owned by uid ${own:-unknown}, not by uid $(id -u). Ship the file from MDM as a regular file or a root-owned link, then re-run."
    # Another account that owns, or may write, the link's directory could replace the link between this check and
    # the read. A link is kept only in a directory no other account can write, sticky or not.
    # -L: a directory reached through a symlink is judged by its target; without it Linux reads a link as 777 and macOS as the link's own 0755.
    st="$(stat -L -c '%a %u' "$(dirname "${cur}")" 2>/dev/null || stat -L -f '%OLp %u' "$(dirname "${cur}")" 2>/dev/null || true)"
    [ -n "${st}" ] || die "wardyn-desktop.sh: cannot stat $(dirname "${cur}") — refusing a link whose directory's mode and owner are unknown"
    perm=$(( 8#${st%% *} ))
    if [ "${st##* }" != "$(id -u)" ]; then
      die "wardyn-desktop.sh: ${cur} is a symlink in $(dirname "${cur}"), a directory owned by uid ${st##* }, not uid $(id -u), so that account can replace the link. Ship the file from MDM as a regular file, or keep the link in a directory only root can write, then re-run."
    fi
    if [ $(( perm & 0022 )) -ne 0 ]; then
      die "wardyn-desktop.sh: ${cur} is a symlink in $(dirname "${cur}"), a group/world-writable directory (mode ${st%% *}). A link is kept only in a directory no other account can write, sticky bit or not. Ship the file from MDM as a regular file, or keep the link in a directory only root can write, then re-run."
    fi
    refuse_shared_parents "${cur}" "$1"
    next="$(readlink "${cur}")" || die "wardyn-desktop.sh: cannot read the symlink ${cur}"
    case "${next}" in /*) cur="${next}" ;; *) cur="$(dirname "${cur}")/${next}" ;; esac
  done
  if [ "${hops}" -gt 0 ]; then
    # The file the last link names: its directory gets the same rule, or another account could swap the file.
    st="$(stat -L -c '%a %u' "$(dirname "${cur}")" 2>/dev/null || stat -L -f '%OLp %u' "$(dirname "${cur}")" 2>/dev/null || true)"
    [ -n "${st}" ] || die "wardyn-desktop.sh: cannot stat $(dirname "${cur}") — refusing a link whose target's directory mode and owner are unknown"
    perm=$(( 8#${st%% *} ))
    if [ "${st##* }" != "$(id -u)" ] || [ $(( perm & 0022 )) -ne 0 ]; then
      die "wardyn-desktop.sh: $1 names ${cur}, in $(dirname "${cur}"), a directory owned by uid ${st##* } or group/world-writable (mode ${st%% *}), so another account could replace the file. Keep the file in a directory only root can write, then re-run."
    fi
    refuse_shared_parents "${cur}" "$1"
  fi
  st="$(stat -L -c '%a %u' "$1" 2>/dev/null || stat -L -f '%OLp %u' "$1" 2>/dev/null || true)"
  [ -n "${st}" ] || die "wardyn-desktop.sh: cannot stat $1 — refusing to use a file whose mode and owner are unknown"
  perm=$(( 8#${st%% *} ))
  if [ "${st##* }" != "$(id -u)" ] || [ $(( perm & 0022 )) -ne 0 ]; then
    die "wardyn-desktop.sh: $1 is owned by uid ${st##* } and/or group/world-writable (mode ${st%% *}) — this root process acts on it, so it must be writable by root alone. Ship it from MDM as root-owned 0644 (docs/DESKTOP.md 'The MDM file table'), then re-run."
  fi
}
refuse_shared_write "${ENV_FILE}"
for _f in "${MANAGED_DIR}/policy.json" "${SITE_CONFIG}" "${MINT_PENDING}"; do
  if [ -f "${_f}" ]; then refuse_shared_write "${_f}"; fi
done
unset _f

# The per-device secret-store key: a VALUE in WARDYN_AGE_KEY, not a path (no
# WARDYN_AGE_KEY_FILE exists) — see docs/DESKTOP.md "A note on the mechanism".
load_age_key() { WARDYN_AGE_KEY="$(cat "${AGE_FILE}")"; export WARDYN_AGE_KEY; }
AGE_LOADED=0
if [ -f "${AGE_FILE}" ] && [ -s "${AGE_FILE}" ]; then load_age_key; AGE_LOADED=1; fi

# secret.env carries WARDYN_AUDIT_SINKS' live bearer token — export into this
# process's env (compose interpolation prefers shell env over --env-file) so
# it is never written into a compose var file on disk.
if [ -f "${SECRET_FILE}" ]; then
  # `.` EXECUTES this file, as root, on every timer tick, out of a 0755
  # directory install.sh creates — so its mode and owner are a trust boundary,
  # not formatting. docs/DESKTOP.md's MDM file table asserts 0600 for exactly
  # this reason (the row above it marks wardyn.env 0644 and says "readable is
  # fine", so the table is distinguishing them on purpose) and nothing enforced
  # it. Two different failures, two different answers:
  #
  #   not owned by us, or group/other WRITABLE  -> whoever can write it chooses
  #     the shell code this root process runs on the next tick. REFUSE: chmod
  #     cannot un-run a line that is already in the file.
  #   merely group/other READABLE -> the SIEM bearer token inside
  #     WARDYN_AUDIT_SINKS and WARDYN_OIDC_CLIENT_SECRET have been readable by
  #     every local account. Re-assert 0600 (the same "re-assert, don't assume"
  #     posture the rest of this launcher runs on, and what scripts/setup.sh
  #     does for age.key) and say so loudly, because the exposure has already
  #     happened and those are org-wide credentials worth rotating.
  #
  # `stat -c` is GNU/Linux, `stat -f` is BSD/macOS; this tier ships both.
  _sec_stat="$(stat -c '%a %u' "${SECRET_FILE}" 2>/dev/null || stat -f '%OLp %u' "${SECRET_FILE}" 2>/dev/null || true)"
  [ -n "${_sec_stat}" ] || die "wardyn-desktop.sh: cannot stat ${SECRET_FILE} — refusing to source a file whose mode and owner are unknown"
  _sec_perm=$(( 8#${_sec_stat%% *} ))
  _sec_uid="${_sec_stat##* }"
  if [ "${_sec_uid}" != "$(id -u)" ] || [ $(( _sec_perm & 0022 )) -ne 0 ]; then
    die "wardyn-desktop.sh: ${SECRET_FILE} is owned by uid ${_sec_uid} and/or group/world-writable (mode ${_sec_stat%% *}) — this file is SOURCED by this root process, so anyone who can write it runs code as root here. Ship it from MDM as root-owned 0600 (docs/DESKTOP.md 'The MDM file table'), then re-run."
  fi
  if [ $(( _sec_perm & 0077 )) -ne 0 ]; then
    warn "${SECRET_FILE} was mode ${_sec_stat%% *}, not 0600 — its SIEM bearer token and OIDC client secret were readable by every local account on this device. Re-asserting 0600; rotate those credentials and fix the MDM payload's mode."
    chmod 0600 "${SECRET_FILE}"
  fi
  unset _sec_stat _sec_perm _sec_uid
  set -a
  # shellcheck source=/dev/null
  . "${SECRET_FILE}"
  set +a
fi

# member_env_get FILE KEY prints KEY's envelope value as compose reads it: the last assignment `[export ]KEY<sep>VALUE`,
# <sep> being `=` or `:` with optional spaces around it, a UTF-8 BOM and a CR line end ignored. A quoted value is what
# its quotes hold; an unquoted one loses its surrounding spaces and a trailing ` # comment`. Another key's quoted value
# may span lines: nothing inside it is an assignment, and what follows its closing quote is read as a new line. A
# non-comment line that names KEY before any `=`, `:` or `#` (after any indent, a no-break space included, or `export`)
# in any other form dies naming its line number (never its value), so a line this reader cannot parse never reads as
# unset. KEY named later on another variable's line (its value or an inline comment) is that variable's, and is skipped.
# Compose expands `$` in an unquoted or double-quoted value (and `\` escapes inside double quotes), so such a value is
# refused too, naming its line: the check must see what compose sees. A single-quoted value is literal, and refused with
# a `\` before a quote. A quote KEY leaves open on its line is refused.
# Every envelope read in this launcher uses it. Assign its output on a line of its own: inside a test, its refusal
# would not stop the launcher.
member_env_get() {
  local bom line v found="" n=0 vn=0 quote="" opens="^[^=:]*[=:][[:space:]]*([\"'])(.*)$"
  bom="$(printf '\357\273\277')"
  [ -f "$1" ] || return 0
  while IFS= read -r line || [ -n "${line}" ]; do
    n=$((n + 1))
    if [ "${n}" -eq 1 ]; then line="${line#"${bom}"}"; fi
    line="${line%$'\r'}"
    while :; do
      if [ -n "${quote}" ]; then
        member_env_close "${quote}" "${line}" || break
        quote="" line="${AFTER_QUOTE}"
      fi
      if [[ ${line} =~ ^[[:space:]]*# ]]; then break; fi
      if [[ ${line} =~ ^[[:space:]]*(export[[:space:]]+)?$2[[:space:]]*[=:](.*)$ ]]; then
        v="${BASH_REMATCH[2]}" found=1 vn="${n}"
      elif [[ ${line} =~ ^([^=:#]*[^A-Za-z0-9_=:#])?$2([^A-Za-z0-9_]|$) ]]; then
        die "wardyn-desktop.sh: line ${n} of $1 names $2 but is not of the form $2=value (or $2: value, optionally after export). Rewrite that line so this launcher can read it, then re-run."
      fi
      [[ ${line} =~ ${opens} ]] || break
      quote="${BASH_REMATCH[1]}" line="${BASH_REMATCH[2]}"
    done
  done <"$1"
  [ -n "${found}" ] || return 0
  v="${v#"${v%%[![:space:]]*}"}"
  case "${v}" in
    \"*) v="${v#\"}"; case "${v}" in *\"*) ;; *) member_env_unclosed "$1" "$2" "${vn}" ;; esac; v="${v%%\"*}"
      case "${v}" in *'$'*|*\\*) member_env_expands "$1" "$2" "${vn}" ;; esac ;;
    \'*) v="${v#\'}"; case "${v}" in *\'*) ;; *) member_env_unclosed "$1" "$2" "${vn}" ;; esac; v="${v%%\'*}"
      case "${v}" in *\\) die "wardyn-desktop.sh: line ${vn} of $1 sets $2 to a single-quoted value with \\' in it, which this launcher does not read. Put the value in double quotes, with no backslash, then re-run." ;; esac ;;
    \#*) v="" ;;
    *) v="${v%%[[:space:]]#*}"; v="${v%"${v##*[![:space:]]}"}"
      case "${v}" in *'$'*) member_env_expands "$1" "$2" "${vn}" ;; esac ;;
  esac
  printf '%s' "${v}"
}
# member_env_close QUOTE TEXT sets AFTER_QUOTE to what follows the first QUOTE in TEXT that no `\` escapes, or fails.
member_env_close() {
  local LC_ALL=C closed="^([^\\$1]|\\\\.)*$1(.*)\$"
  [[ $2 =~ ${closed} ]] && AFTER_QUOTE="${BASH_REMATCH[2]}"
}
member_env_unclosed() { # FILE KEY LINE
  die "wardyn-desktop.sh: line $3 of $1 opens a quoted $2 value that does not close on that line; compose would read on into the next lines. Close the quote on the same line, then re-run."
}
member_env_expands() { # FILE KEY LINE
  die "wardyn-desktop.sh: line $3 of $1 sets $2 to a value with \$ (or \\ inside double quotes), which compose expands, so this launcher cannot know the value compose will use. Put the value in single quotes, then re-run."
}
# member_byte_len VALUE is VALUE's length in bytes, as wardynd measures the token, whatever the locale.
member_byte_len() {
  local LC_ALL=C
  printf '%s' "${#1}"
}

# Read the image pins FROM THE ENVELOPE, in every line form compose accepts: an
# exported value beats the env-file, so a pin this shell misread as absent would
# lose to the fallback. With no pin the device runs the release this launcher
# shipped with, not :latest, which main moves several times a day.
WARDYN_WARDYND_IMAGE="$(member_env_get "${ENV_FILE}" WARDYN_WARDYND_IMAGE)"
if [ -z "${WARDYN_WARDYND_IMAGE}" ]; then
  WARDYN_WARDYND_IMAGE="${WARDYN_RELEASE_WARDYND_IMAGE}"
  warn "${ENV_FILE} pins no WARDYN_WARDYND_IMAGE; running this launcher's own release, ${WARDYN_WARDYND_IMAGE}. Pin a digest there (docs/DESKTOP.md 'Upgrade, rollback, uninstall')."
fi
export WARDYN_WARDYND_IMAGE
# Same for the egress sidecar, which deploy/desktop/ set NOWHERE: the base
# compose file then handed wardynd `wardyn/wardyn-proxy:local`, a ref no laptop
# can resolve, so EVERY run's proxy sidecar was unresolvable. CI never caught it
# because CI builds the proxy from the checkout.
WARDYN_PROXY_IMAGE="$(member_env_get "${ENV_FILE}" WARDYN_PROXY_IMAGE)"
if [ -n "${WARDYN_PROXY_IMAGE}" ]; then
  export WARDYN_PROXY_IMAGE
fi

# An explicit envelope value wins over auto-detection. This is the escape hatch
# for the tier's likeliest install failure: this script runs as ROOT (a
# LaunchDaemon, or a system systemd unit), while Docker Desktop, Colima,
# rootless Docker and Podman all expose a PER-USER socket. Auto-detection shells
# `docker context inspect`, which as root reads ROOT's contexts, not the
# enrolled user's — so it silently resolves the wrong daemon, or none.
#
# CI never surfaces this: its daemon is root-reachable and the question does not
# arise. MDM sets WARDYN_DOCKER_SOCK in wardyn.env when the fleet's runtime is
# per-user. docs/DESKTOP.md "Which Docker socket" has the matrix.
_env_sock="$(member_env_get "${ENV_FILE}" WARDYN_DOCKER_SOCK)"
if [ -n "${_env_sock}" ]; then
  # WARDYN_DOCKER_SOCK is left to wardyn_pick_docker_host (below), which derives it from
  # DOCKER_HOST: a Colima/Rancher host-side socket is not bind-mountable, so the mount
  # must be the in-VM /var/run/docker.sock. Exporting the envelope value verbatim skipped that.
  unset WARDYN_DOCKER_SOCK
  export DOCKER_HOST="unix://${_env_sock}"
fi
unset _env_sock

wardyn_pick_docker_host  # DOCKER_HOST / WARDYN_DOCKER_SOCK, incl. Colima/Rancher

# Refuse LOUDLY rather than hang or half-start. Without this the failure is a
# compose error fifty lines in, or worse, a converge that "succeeds" against a
# daemon that is not the one the developer uses.
if ! docker info >/dev/null 2>&1; then
  die "wardyn-desktop.sh: no reachable Docker daemon.
  Tried: DOCKER_HOST='${DOCKER_HOST:-<unset>}', WARDYN_DOCKER_SOCK='${WARDYN_DOCKER_SOCK:-<unset>}'.
  This script runs as root; Docker Desktop, Colima, rootless Docker and Podman
  all expose a PER-USER socket that root cannot see by default. Set
  WARDYN_DOCKER_SOCK in ${ENV_FILE} to that socket's absolute path
  (e.g. /Users/<user>/.colima/default/docker.sock, or
  /run/user/<uid>/docker.sock for rootless Linux) and MDM will carry it to
  every device. See docs/DESKTOP.md 'Which Docker socket'."
fi

# install.sh found no Docker daemon (or no image) to mint with; there is one now. The image is the one it recorded.
if [ ! -f "${AGE_FILE}" ] || [ ! -s "${AGE_FILE}" ]; then
  _img="$(cat "${MINT_PENDING}" 2>/dev/null || true)"  # gone when install.sh finished just now
  log "Minting this device's secret-store age key, which install.sh could not finish"
  wardyn_mint_age_key "${_img}" "${AGE_FILE}" \
    || die "wardyn-desktop.sh: enrolment is still incomplete: '${_img} -gen-age-key' gave no key that could be saved, so ${AGE_FILE} holds none. Check the message above, if any, and that this host can pull that image; this job tries again every 300s, or re-run install.sh (WARDYN_INSTALL_IMAGE names another image)"
  unset _img
fi
rm -f "${MINT_PENDING}" "${AGE_FILE}".tmp.??????  # the second: a killed mint's copy of the key
# Read from the file, not from the mint: install.sh running at the same time may have been the one to write it.
[ "${AGE_LOADED}" = 1 ] || load_age_key

COMPOSE_FILE="${REPO_ROOT}/deploy/desktop/docker-compose.yaml"  # includes deploy/compose/docker-compose.yaml
# The included stack mounts the managed dir read-only at this same path inside
# the container; unset (every non-desktop deployment) it mounts an empty path.
export WARDYN_MANAGED_DIR="${MANAGED_DIR}"
compose() { docker compose --env-file "${ENV_FILE}" -f "${COMPOSE_FILE}" -p wardyn-desktop "$@"; }

if [ "${SUBCOMMAND}" = "down" ]; then
  if [ "${PURGE}" -eq 1 ]; then
    warn "wardyn-desktop.sh: --purge DESTROYS the Postgres volume: every run, every recording, and the whole append-only audit log. This cannot be undone."
    warn "wardyn-desktop.sh: ${AGE_FILE} is NOT removed — deleting it orphans every secret stored on this device. Remove it deliberately, with the uninstaller."
    compose down -v
    log "wardyn-desktop: down (volumes destroyed)"
  else
    compose down
    log "wardyn-desktop: down (data kept; use 'down --purge' to destroy the Postgres volume)"
  fi
  exit 0
fi

# require_admin_token REASON refuses to go on while the admin token is missing, the published demo one or short.
# Sign-in and member mode both separate administrators from everyone else, and that token bypasses the separation.
require_admin_token() {
  local token
  [ -f "${SECRET_FILE}" ] || die "wardyn-desktop.sh: ${SECRET_FILE} not found — $1 does not start until MDM delivers it with WARDYN_ADMIN_TOKEN (docs/DESKTOP.md 'The MDM file table')"
  if [ -n "${WARDYN_ADMIN_TOKEN+x}" ]; then
    token="${WARDYN_ADMIN_TOKEN}"
  else
    token="$(member_env_get "${ENV_FILE}" WARDYN_ADMIN_TOKEN)"
    # The envelope ships 0644. While it is where the token comes from, no other account may read it.
    if [ -n "${token}" ] && [ -n "$(find -L "${ENV_FILE}" \( -perm -040 -o -perm -004 \))" ]; then
      warn "${ENV_FILE} carries WARDYN_ADMIN_TOKEN and other accounts on this device could read it. Setting it to 0600; ship the token in ${SECRET_FILE} and replace it."
      chmod 0600 "${ENV_FILE}"
    fi
  fi
  if [ -z "${token}" ] || [ "${token}" = "demo-admin-token" ] || [ "$(member_byte_len "${token}")" -lt 32 ]; then
    die "wardyn-desktop.sh: $1 needs WARDYN_ADMIN_TOKEN in ${SECRET_FILE}: at least 32 bytes and not the published demo token, or every local account can act as an administrator. Have MDM ship it (docs/DESKTOP.md 'The MDM file table'), then re-run."
  fi
}

# Member mode (WARDYN_USER_DESKTOP) asserts the developer is never an admin, and the admin token is what keeps it so:
# without one, compose substitutes the PUBLISHED demo token, which wardynd refuses to start member mode with, so
# the stack would restart in a loop. Until MDM has delivered secret.env with a real token, refuse to bring
# the stack up; `down` above still stops an incomplete install. Each value is taken from the process environment
# (secret.env included) when it is set there, else from the envelope, the order compose uses. The truthy spellings
# are wardynd's own, and a WARDYN_USER_DESKTOP that is neither on nor off is refused.
if [ -n "${WARDYN_USER_DESKTOP+x}" ]; then
  MEMBER="${WARDYN_USER_DESKTOP}"
else
  MEMBER="$(member_env_get "${ENV_FILE}" WARDYN_USER_DESKTOP)"
fi
case "$(printf '%s' "${MEMBER}" | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]')" in
  ''|0|false|no|off) ;;
  1|true|yes|on)
    require_admin_token "member mode (WARDYN_USER_DESKTOP)"
    ;;
  *) die "wardyn-desktop.sh: WARDYN_USER_DESKTOP is not a value this launcher reads as on or off — use 1/true/yes/on or 0/false/no/off" ;;
esac
unset MEMBER

# Sign-in (OIDC) without member mode: the same token would let any local account skip the sign-in.
if [ -n "${WARDYN_OIDC_ISSUER+x}" ]; then
  ISSUER="${WARDYN_OIDC_ISSUER}"
else
  ISSUER="$(member_env_get "${ENV_FILE}" WARDYN_OIDC_ISSUER)"
fi
[ -z "${ISSUER}" ] || require_admin_token "sign-in (WARDYN_OIDC_ISSUER)"

# Local mode off with neither: the admin token is the only way in, and the published one still starts.
LOCAL="${WARDYN_LOCAL_MODE-$(member_env_get "${ENV_FILE}" WARDYN_LOCAL_MODE 2>/dev/null || true)}"
TOKEN="${WARDYN_ADMIN_TOKEN-$(member_env_get "${ENV_FILE}" WARDYN_ADMIN_TOKEN 2>/dev/null || true)}"
case "$(printf '%s' "${LOCAL}" | tr '[:upper:]' '[:lower:]'):${TOKEN}" in
  1:*|true:*|yes:*|on:*) ;;
  *:|*:demo-admin-token)
    warn "WARDYN_LOCAL_MODE is not on and WARDYN_ADMIN_TOKEN is the published demo token, so every local account can act as an administrator. Set WARDYN_ADMIN_TOKEN in ${SECRET_FILE} to 32 or more random bytes." ;;
esac
unset LOCAL TOKEN

# --pull missing, not --pull always: `always` makes every 300s tick a registry
# round-trip, so an offline laptop dies here under `set -euo pipefail` and the
# stack does not come up AT ALL even though every image is already local. With
# the envelope pins above, an upgrade is an MDM rewrite of wardyn.env rather
# than a tag moving under the fleet, so there is nothing for `always` to catch.
# The published port, resolved the way compose resolves it: the process
# environment (secret.env is sourced into it above), then the envelope, then
# 8080. compose reads wardyn.env itself as --env-file, so this shell has to read
# the same key or it probes a port nothing publishes. member_env_get, never `.`: the
# envelope is not shell code and is not sourced. A variable that is SET but
# empty (a blank line in secret.env under set -a) still wins over the envelope,
# as it does in compose, where ${WARDYN_UP_PORT:-8080} then gives 8080. It is
# checked before compose is asked to publish it.
if [ -n "${WARDYN_UP_PORT+x}" ]; then
  PORT="${WARDYN_UP_PORT}"
else
  PORT="$(member_env_get "${ENV_FILE}" WARDYN_UP_PORT)"
fi
PORT="${PORT:-8080}"
case "${PORT}" in
  ''|*[!0-9]*) die "wardyn-desktop.sh: WARDYN_UP_PORT is '${PORT}' — it must be a port number from 1 to 65535 (set in ${ENV_FILE} or secret.env)" ;;
esac
if [ "${#PORT}" -gt 5 ] || [ "$(( 10#${PORT} ))" -lt 1 ] || [ "$(( 10#${PORT} ))" -gt 65535 ]; then
  die "wardyn-desktop.sh: WARDYN_UP_PORT is '${PORT}' — it must be a port number from 1 to 65535 (0 is refused: the desktop does not support an ephemeral port)"
fi

# The server-side OIDC issuer, resolved the same way. compose defaults it to
# Dex's http://dex:5556, which no desktop stack runs, so an envelope naming a
# real IdP and no internal issuer would send boot discovery nowhere. Set in
# neither place, it is the issuer itself; a loopback issuer is the Dex demo's
# and keeps compose's default.
INTERNAL_ISSUER="$(member_env_get "${ENV_FILE}" WARDYN_OIDC_INTERNAL_ISSUER)"
if [ -z "${WARDYN_OIDC_INTERNAL_ISSUER+x}" ] && [ -z "${INTERNAL_ISSUER}" ]; then
  case "${ISSUER}" in
    ''|http://localhost:*|http://127.0.0.1:*) ;;
    *) export WARDYN_OIDC_INTERNAL_ISSUER="${ISSUER}" ;;
  esac
fi

# Docker Compose 2.24.4 is the first release where the `!override` in
# docker-compose.ports.yaml replaces a published-port list; 2.24.0 merges it and
# still publishes 5432 and 8081 (#2165). Succeeds when the installed plugin
# is older. A version string it cannot parse is not treated as too old.
compose_too_old() {
  _cv="$(docker compose version --short 2>/dev/null)"; _cv="${_cv#v}"
  case "${_cv}" in [0-9]*.[0-9]*.[0-9]*) ;; *) return 1 ;; esac
  _cr="${_cv#*.}"; _cp="${_cr#*.}"
  [ $(( ${_cv%%.*} * 1000000 + ${_cr%%.*} * 1000 + ${_cp%%[!0-9]*} )) -lt 2024004 ]
}
compose_too_old && die "wardyn-desktop.sh: Docker Compose $(docker compose version --short) is older than 2.24.4, which the desktop stack needs to drop the Postgres and relay port publishes — upgrade the Compose plugin"

log "Bringing up the desktop compose stack (image ${WARDYN_WARDYND_IMAGE})"
compose up -d --no-build --pull missing

BASE_URL="http://127.0.0.1:${PORT}"
log "Waiting for ${BASE_URL}/healthz"
if ! wait_healthy "${BASE_URL}" 60 1; then
  # "did not become healthy" on its own sends a developer to the wrong place.
  # The commonest cause on a laptop is benign and self-healing: OIDC discovery
  # cannot reach the IdP off-VPN, so wardynd fails boot LOUDLY inside its 30s
  # budget (deliberate — an authenticator that half-exists is worse than one
  # that refuses), Docker's `restart: unless-stopped` restarts it, and this
  # timer re-asserts every 300s. It recovers by itself the moment the network
  # is back. Print the reason instead of making them go find it.
  warn "wardyn-desktop.sh: wardynd did not become healthy. Last lines:"
  compose logs --tail 25 wardynd 2>&1 | sed 's/^/    /' >&2 || true
  warn "wardyn-desktop.sh: on a laptop the usual cause is an unreachable IdP (off-VPN):"
  warn "  OIDC discovery has a 30s boot budget and fails CLOSED rather than serving"
  warn "  authenticated routes with no authenticator. Docker restarts wardynd and this"
  warn "  job re-asserts every 300s, so it recovers on its own once the network is back."
  warn "  A captive portal is the slow case: DNS resolves and the request hangs, so the"
  warn "  full 30s budget is spent before each retry."
  die "wardyn-desktop.sh: wardynd did not become healthy (docker compose -p wardyn-desktop logs wardynd)"
fi
log "wardynd healthy"

# Site-config, held to the file on every tick. `wardyn site-config set` replaces the settings
# it manages and leaves the rest as stored (integrations, runners.enabled,
# onboarding_completed_at, the egress baseline and the recording level; see
# `wardyn site-config set --help` and docs/DESKTOP.md "Posture switches are env
# vars, never site-config"). Each set is a save that records a site_config.write
# audit event, so a tick runs it only when there is something to put back: the file
# changed, or the stored settings are no longer the ones the last set left (a console
# edit, a new database). The file stays the authority.
#
# Runs the CLI baked into the image, in-container. This used to be gated on
# WARDYN_LOCAL_MODE=true, skipping the m-prime (SSO) variant with "the SSO
# envelope variant has no CLI-usable credential here" — and that PREMISE was
# wrong, which is why the gate is gone rather than worked around.
#
# The credential exists on both variants:
#   local mode  the loopback-equivalent peer is trusted with no token
#               (WARDYN_LOCAL_TRUST_FORWARDER in the base compose file)
#   m-prime     WARDYN_ADMIN_TOKEN ships in /etc/wardyn/secret.env, is sourced
#               above, and compose interpolates it into the wardynd container —
#               so `compose exec` INHERITS it and the CLI reads it from the
#               environment. It authenticates even with OIDC configured: a
#               rejected session cookie falls through to admin-token auth.
#
# No `-e` flag is needed or wanted: this shell has no such variable (only
# secret.env is sourced into it), and the container already carries it.
#
# UPSTREAM PROXY: site-config may set a corporate proxy, and the corp-proxy hop
# defers the post-DNS IP re-vet to that proxy — so this auto-apply asserts that
# residual on every laptop, every boot, with no human in the loop. That is a
# deliberate, recorded decision (docs/DESKTOP.md); the org authored the file MDM
# pushed.
#
# The file is read once, so site-config.applied never records a file that MDM delivered while an older one was being
# applied. It holds the file last applied and the settings that set printed (secret names, never values).
# A file that names a logo is applied on every tick: the logo's bytes can change while the file and the settings do not.
site_config() { compose exec -T wardynd /usr/local/bin/wardyn site-config "$@"; }
SITE_APPLIED="${MANAGED_DIR}/site-config.applied"
if [ ! -f "${SITE_CONFIG}" ]; then
  log "No ${SITE_CONFIG} delivered yet — skipping site-config set"
elif site_file="$(cat "${SITE_CONFIG}")"; then
  if [[ "${site_file}" != *'"logo_path"'* ]] && [ -f "${SITE_APPLIED}" ] && stored="$(site_config get)" \
    && [ "$(cat "${SITE_APPLIED}")" = "$(printf '%s\n%s' "${site_file}" "${stored}")" ]; then
    log "${SITE_CONFIG} is in force already"
  elif stored="$(printf '%s\n' "${site_file}" | site_config set -)"; then
    log "Applied ${SITE_CONFIG}; it replaces console edits of the settings it names"
    { ( umask 077; printf '%s\n%s\n' "${site_file}" "${stored}" > "${SITE_APPLIED}.new" ) \
      && mv -f "${SITE_APPLIED}.new" "${SITE_APPLIED}"; } \
      || warn "wardyn-desktop.sh: could not write ${SITE_APPLIED}, so the next run applies the file again"
  else
    warn "wardyn-desktop.sh: site-config set failed (non-fatal — the stack is up; see docker compose -p wardyn-desktop logs wardynd)"
  fi
else
  warn "wardyn-desktop.sh: could not read ${SITE_CONFIG}, so the settings stored before stay in force; the next run tries again"
fi

log "wardyn-desktop: up (${BASE_URL})"
