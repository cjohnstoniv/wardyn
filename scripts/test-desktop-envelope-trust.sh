#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# No-docker, no-network checks of the owner and mode rules the desktop launcher (deploy/desktop/wardyn-desktop.sh)
# holds the files MDM delivers to, before it acts on them as root.
#
# Usage: scripts/test-desktop-envelope-trust.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DESK_DIR="${REPO_ROOT}/deploy/desktop"
fail() { echo "test-desktop-envelope-trust: FAIL: $*" >&2; exit 1; }

# ── F185: /etc/wardyn/secret.env is a trust boundary, not formatting ────────
#
# wardyn-desktop.sh dot-sources it AS ROOT on every timer tick, out of a 0755
# directory install.sh creates. `.` EXECUTES the file, so its mode and owner
# decide who chooses the code root runs — and docs/DESKTOP.md's MDM file table
# asserted 0600 with nothing enforcing it. Driven for real: each fixture's
# secret.env carries a `touch PWNED` line, so "was it sourced" is observable.
#
# Daemon-free by construction, like the rest of this file: `docker` is a PATH
# stub that answers everything with success and DOCKER_HOST points at a socket
# that does not exist, so nothing past the gate can reach a real daemon.
DESKTOP_SH="${DESK_DIR}/wardyn-desktop.sh"
[ -f "${DESKTOP_SH}" ] || fail "${DESKTOP_SH} not found"
F185_TMP="$(mktemp -d)"
trap 'rm -rf "${F185_TMP}"' EXIT
mkdir -p "${F185_TMP}/bin"
printf '#!/usr/bin/env bash\nexit 0\n' > "${F185_TMP}/bin/docker"
# curl too: the launcher's wait_healthy polls /healthz for up to 60s before it
# gives up, and this fixture has no stack. A stub that answers immediately keeps
# these three cases sub-second AND keeps the run entirely off the network.
printf '#!/usr/bin/env bash\nexit 0\n' > "${F185_TMP}/bin/curl"
chmod +x "${F185_TMP}/bin/docker" "${F185_TMP}/bin/curl"

f185_fixture() { # MODE -> managed dir
  local mode="$1" md
  md="$(mktemp -d -p "${F185_TMP}")"
  printf 'WARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:aa\n' > "${md}/wardyn.env"
  chmod 0644 "${md}/wardyn.env"
  printf 'AGE-SECRET-KEY-1FAKE\n' > "${md}/age.key"
  # secret.env IS a shell script, which is what dot-sourcing means.
  printf 'WARDYN_OIDC_CLIENT_SECRET=s3cret\ntouch "%s/PWNED"\n' "${md}" > "${md}/secret.env"
  chmod "${mode}" "${md}/secret.env"
  printf '%s' "${md}"
}
f185_run() { # MANAGED_DIR -> combined output (never fatal here)
  timeout 30 env PATH="${F185_TMP}/bin:${PATH}" \
      DOCKER_HOST="unix:///nonexistent-f185.sock" \
      WARDYN_MANAGED_DIR="$1" \
      "${DESKTOP_SH}" up 2>&1 || true
}

# 1. group+world WRITABLE: anyone on the box chooses the code root runs.
md="$(f185_fixture 0666)"; out="$(f185_run "${md}")"
[ ! -e "${md}/PWNED" ] \
  || fail "wardyn-desktop.sh SOURCED a world-writable ${md}/secret.env as root — any local account can put a command in that file and have this timer run it (F185)"
printf '%s' "${out}" | grep -i 'writable' >/dev/null \
  || fail "wardyn-desktop.sh refused a world-writable secret.env without saying the mode was why — the MDM operator cannot fix what is not named (F185). Got: $(printf '%s' "${out}" | tail -1)"

# 2. group/world READABLE (0644 — the mode docs/DESKTOP.md's table forbids):
#    the SIEM bearer token and OIDC client secret were readable by every local
#    account. Not a refusal (nothing has executed), but the exposure already
#    happened, so: re-assert 0600 and say it loudly enough to rotate.
md="$(f185_fixture 0644)"; out="$(f185_run "${md}")"
mode="$(stat -c '%a' "${md}/secret.env" 2>/dev/null || stat -f '%OLp' "${md}/secret.env")"
[ "${mode}" = "600" ] \
  || fail "a 0644 secret.env was left at mode ${mode} — its live credentials stay readable by every local account on the device (F185)"
printf '%s' "${out}" | grep -i 'readable by every local account' >/dev/null \
  || fail "wardyn-desktop.sh silently re-permed a 0644 secret.env — the credentials in it are org-wide and already exposed, so this has to be loud enough to trigger a rotation (F185)"

# 3. the counterweight: a correct 0600 file must still be sourced, or 1 and 2
#    are satisfied by a launcher that stopped reading secrets at all.
md="$(f185_fixture 0600)"; f185_run "${md}" >/dev/null
[ -e "${md}/PWNED" ] \
  || fail "a root-owned 0600 secret.env was NOT sourced — the audit-sink bearer token and OIDC client secret never reach the stack (F185)"
echo "test-desktop-envelope-trust: secret.env trust-boundary invariants PASS"

# An empty age.key would hand wardynd an empty WARDYN_AGE_KEY, which boots on a
# per-boot key that cannot decrypt anything after a restart.
md="$(f185_fixture 0600)"; : > "${md}/age.key"; out="$(f185_run "${md}")"
printf '%s' "${out}" | grep 'not found or empty' >/dev/null \
  || fail "wardyn-desktop.sh did not refuse an empty ${md}/age.key: $(printf '%s' "${out}" | tail -1)"
echo "test-desktop-envelope-trust: empty age.key refusal PASS"

# 4. The other MDM envelope files the launcher acts on as root (wardyn.env,
#    policy.json, site-config.json) get the same owner and write rule: one
#    another account can write is refused before anything is sourced or run;
#    readable stays fine (the table ships them 0644).
for f in wardyn.env policy.json site-config.json; do
  md="$(f185_fixture 0600)"
  [ -f "${md}/${f}" ] || printf '{}\n' > "${md}/${f}"
  chmod 0666 "${md}/${f}"
  out="$(f185_run "${md}")"
  [ ! -e "${md}/PWNED" ] \
    || fail "wardyn-desktop.sh went on past a group/world-writable ${f} — whoever can write it chooses what this root process runs"
  printf '%s' "${out}" | grep "${f} is owned by uid .* group/world-writable" >/dev/null \
    || fail "wardyn-desktop.sh did not refuse a group/world-writable ${f} by name. Got: $(printf '%s' "${out}" | tail -1)"
done
md="$(f185_fixture 0600)"
printf '{}\n' > "${md}/policy.json"; printf '{}\n' > "${md}/site-config.json"
chmod 0644 "${md}/policy.json" "${md}/site-config.json"
f185_run "${md}" >/dev/null
[ -e "${md}/PWNED" ] \
  || fail "root-owned 0644 envelope files were refused — the check must refuse only what another account can write"
# A symlinked wardyn.env is judged by the file it points at: a link to a
# root-owned 0644 file starts as it does today.
md="$(f185_fixture 0600)"
mkdir "${md}/real"; chmod 0755 "${md}/real"; mv "${md}/wardyn.env" "${md}/real/wardyn.env"; ln -s real/wardyn.env "${md}/wardyn.env"
f185_run "${md}" >/dev/null
[ -e "${md}/PWNED" ] \
  || fail "a symlinked wardyn.env pointing at a root-owned 0644 file was refused — the check must follow the link"
# ...but a link another account owns is refused by name: the link must be owned by the launcher's
# uid, as the file it names must be. The launcher is run with an `id` that names a different uid than the link's owner.
md="$(f185_fixture 0600)"
mkdir "${md}/real"; chmod 0755 "${md}/real"; mv "${md}/wardyn.env" "${md}/real/wardyn.env"; ln -s real/wardyn.env "${md}/wardyn.env"
printf '#!/usr/bin/env bash\necho 4242\n' > "${F185_TMP}/bin/id"; chmod +x "${F185_TMP}/bin/id"
out="$(f185_run "${md}")"; rm -f "${F185_TMP}/bin/id"
grep -q 'wardyn.env is a symlink owned by uid' <<<"${out}" \
  || fail "wardyn-desktop.sh did not refuse a symlinked wardyn.env that another account owns. Got: $(printf '%s' "${out}" | tail -1)"
# ...and so is a link in a directory another account can write, which could replace the link between
# the check and the read. The same link in a directory only the launcher's uid writes starts (above).
md="$(f185_fixture 0600)"
mkdir "${md}/real"; mv "${md}/wardyn.env" "${md}/real/wardyn.env"; ln -s real/wardyn.env "${md}/wardyn.env"
chmod 0777 "${md}"
out="$(f185_run "${md}")"; chmod 0700 "${md}"
[ ! -e "${md}/PWNED" ] \
  || fail "wardyn-desktop.sh went on past a symlinked wardyn.env in a world-writable directory"
grep -q 'wardyn.env is a symlink in .* group/world-writable' <<<"${out}" \
  || fail "wardyn-desktop.sh did not refuse a symlinked wardyn.env in a directory another account can write. Got: $(printf '%s' "${out}" | tail -1)"
# ...and a sticky group/world-writable directory is refused the same way: by its mode, never with a claim that
# another account can replace the link (the sticky bit stops that; the launcher refuses the mode anyway).
md="$(f185_fixture 0600)"
mkdir "${md}/real"; mv "${md}/wardyn.env" "${md}/real/wardyn.env"; ln -s real/wardyn.env "${md}/wardyn.env"
chmod 1777 "${md}"
out="$(f185_run "${md}")"; chmod 0700 "${md}"
[ ! -e "${md}/PWNED" ] \
  || fail "wardyn-desktop.sh went on past a symlinked wardyn.env in a sticky world-writable directory"
grep -q 'wardyn.env is a symlink in .*, a group/world-writable directory (mode 1777)' <<<"${out}" \
  || fail "wardyn-desktop.sh did not refuse a symlinked wardyn.env in a sticky directory by its mode. Got: $(printf '%s' "${out}" | tail -1)"
if grep -q 'can replace the link' <<<"${out}"; then
  fail "the refusal of a link in a sticky directory owned by the launcher's uid still says another account can replace it"
fi
# ...and the directory of the file the link names gets the same rule: a link kept in a directory only the
# launcher's uid writes, to a file in a directory another account can write, is refused by name.
md="$(f185_fixture 0600)"
mkdir "${md}/real"; mv "${md}/wardyn.env" "${md}/real/wardyn.env"; ln -s real/wardyn.env "${md}/wardyn.env"
chmod 0777 "${md}/real"
out="$(f185_run "${md}")"; chmod 0755 "${md}/real"
[ ! -e "${md}/PWNED" ] \
  || fail "wardyn-desktop.sh went on past a symlinked wardyn.env whose target sits in a world-writable directory"
grep -q 'wardyn.env names .* group/world-writable' <<<"${out}" \
  || fail "wardyn-desktop.sh did not refuse a symlinked wardyn.env whose target's directory another account can write. Got: $(printf '%s' "${out}" | tail -1)"
# ...and so is a second link in such a directory: every hop's own directory is held to the rule, and the
# refusal names the hop.
md="$(f185_fixture 0600)"
mkdir "${md}/real" "${md}/real2"; mv "${md}/wardyn.env" "${md}/real2/wardyn.env"
ln -s ../real2/wardyn.env "${md}/real/hop"; ln -s real/hop "${md}/wardyn.env"
chmod 0755 "${md}/real2"; chmod 0777 "${md}/real"
out="$(f185_run "${md}")"; chmod 0755 "${md}/real"
[ ! -e "${md}/PWNED" ] \
  || fail "wardyn-desktop.sh went on past a symlinked wardyn.env whose second link sits in a world-writable directory"
grep -q 'real/hop is a symlink in .* group/world-writable' <<<"${out}" \
  || fail "wardyn-desktop.sh did not refuse a second link in a directory another account can write. Got: $(printf '%s' "${out}" | tail -1)"
# ...and a directory reached through a symlink is judged by its target, not by the link: Linux reads a link
# as 777 and macOS as the link's own mode. Both the link's directory (a hop inside the linked directory) and
# the file's directory (the file named through it) are held to the target's mode.
for _shape in final hop; do
  md="$(f185_fixture 0600)"
  mkdir "${md}/real" "${md}/real2"; chmod 0755 "${md}/real" "${md}/real2"
  if [ "${_shape}" = final ]; then
    mv "${md}/wardyn.env" "${md}/real/wardyn.env"; ln -s via/wardyn.env "${md}/wardyn.env"
  else
    mv "${md}/wardyn.env" "${md}/real2/wardyn.env"; ln -s ../real2/wardyn.env "${md}/real/hop"; ln -s via/hop "${md}/wardyn.env"
  fi
  ln -s real "${md}/via"
  f185_run "${md}" >/dev/null
  [ -e "${md}/PWNED" ] \
    || fail "wardyn-desktop.sh refused a symlinked wardyn.env reached through a symlinked directory whose target is 0755 and owner-only (${_shape}) — the directory must be judged by its target"
  rm -f "${md}/PWNED"
  chmod 0777 "${md}/real"
  out="$(f185_run "${md}")"; chmod 0755 "${md}/real"
  [ ! -e "${md}/PWNED" ] \
    || fail "wardyn-desktop.sh went on past a symlinked wardyn.env reached through a symlinked directory whose target is world-writable (${_shape})"
  grep -q 'group/world-writable' <<<"${out}" \
    || fail "wardyn-desktop.sh did not refuse a symlinked directory whose target another account can write (${_shape}). Got: $(printf '%s' "${out}" | tail -1)"
done
unset _shape
# ...and every directory above the file's own is held to the rule too: whoever writes one can swap the directory
# below it. "through" reaches the file by a linked directory whose link sits in the writable one.
for _shape in above through; do
  md="$(f185_fixture 0600)"
  mkdir -p "${md}/open/mid" "${md}/safe"; chmod 0755 "${md}/open" "${md}/open/mid" "${md}/safe"
  if [ "${_shape}" = above ]; then
    mv "${md}/wardyn.env" "${md}/open/mid/wardyn.env"; ln -s open/mid/wardyn.env "${md}/wardyn.env"
  else
    mv "${md}/wardyn.env" "${md}/safe/wardyn.env"; ln -s ../safe "${md}/open/via"; ln -s open/via/wardyn.env "${md}/wardyn.env"
  fi
  f185_run "${md}" >/dev/null
  [ -e "${md}/PWNED" ] || fail "wardyn-desktop.sh refused a symlinked wardyn.env whose parent directories only its uid writes (${_shape})"
  rm -f "${md}/PWNED"; chmod 0777 "${md}/open"
  out="$(f185_run "${md}")"; chmod 0755 "${md}/open"
  [ ! -e "${md}/PWNED" ] || fail "wardyn-desktop.sh went on past a symlinked wardyn.env reached through a world-writable parent directory (${_shape})"
  grep -q 'wardyn.env is reached through .*/open, a directory .* group/world-writable (mode 777)' <<<"${out}" \
    || fail "wardyn-desktop.sh did not name the writable parent directory (${_shape}). Got: $(printf '%s' "${out}" | tail -1)"
done
unset _shape
echo "test-desktop-envelope-trust: envelope file trust-boundary invariants PASS"
