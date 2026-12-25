#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# The desktop tier's enrolment, sign-in and package cases, beside scripts/test-desktop-profile.sh:
#   - sign-in (OIDC) does not start on the published demo admin token; local mode still needs none
#   - the envelope is read as compose reads it, and one carrying the admin token is made 0600
#   - an install with Docker stopped says so, registers the converge job, and the job mints the key later
#   - install.sh and the converge job minting at the same time end with one key, the one the stack started with
#   - a bundle another account can write is copied, and the converge job runs the copy
#   - a second install.sh, or an uninstall, is refused while one runs, so the job's copy is never removed under it
#   - build-desktop-package.sh --rpm builds the .rpm on a host with no dpkg-deb, or fails
#
# No docker, no network, no root: docker, curl, id, chown and systemctl are stubs on a private PATH, and
# install.sh runs from a copy whose /etc and /var paths point into the scratch directory.
#
# Usage: scripts/test-desktop-install.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DESK="${ROOT}/deploy/desktop"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
fail() { echo "test-desktop-install: FAIL: $*" >&2; exit 1; }
last() { tail -"${2:-1}" "$1" | tr '\n' ' '; }

# stubs DIR — docker answers from the word in DIR/docker-is and logs its argv; the rest do nothing real. With a
# DIR/loser, a mint waits: the winner's until the loser's has begun, the loser's until the winner has finished.
stubs() {
  mkdir -p "$1/bin"
  cat > "$1/bin/docker" <<STUB
#!/usr/bin/env bash
echo "\$*" >> "$1/docker.log"
is="\$(cat "$1/docker-is")"
case "\$1" in
  info) [ "\$is" != stopped ] ;;
  run)
    if [ -e "$1/loser" ]; then
      : > "$1/began-\$STUB_WHO"; wait_for="$1/began-\$(cat "$1/loser")"
      [ "\$STUB_WHO" != "\$(cat "$1/loser")" ] || wait_for="$1/winner-done"
      for _ in \$(seq 200); do [ ! -e "\$wait_for" ] || break; sleep 0.1; done
    fi
    [ "\$is" = up ] && echo "AGE-SECRET-KEY-1STUB\${STUB_WHO:-}" ;;
  compose)
    [ "\${2:-}" != version ] || echo 2.30.0
    case " \$* " in *" up -d "*) echo "\${WARDYN_AGE_KEY:-}" > "$1/started-with" ;; esac ;;
esac
STUB
  printf '#!/usr/bin/env bash\necho "$*" >> "%s/systemctl.log"\n' "$1" > "$1/bin/systemctl"
  printf '#!/usr/bin/env bash\n[ "${1:-}" = -u ] && [ -n "${STUB_ROOT:-}" ] && { echo 0; exit 0; }\nexec /usr/bin/id "$@"\n' > "$1/bin/id"
  printf '#!/usr/bin/env bash\necho Linux\n' > "$1/bin/uname"
  for s in curl chown; do printf '#!/usr/bin/env bash\nexit 0\n' > "$1/bin/${s}"; done
  chmod +x "$1/bin/"*
  echo up > "$1/docker-is"; : > "$1/docker.log"; : > "$1/systemctl.log"
}
launch() { # DIR MANAGED_DIR SUBCOMMAND — the real launcher against the stubs
  env -u WARDYN_ADMIN_TOKEN -u WARDYN_OIDC_ISSUER -u WARDYN_USER_DESKTOP -u WARDYN_AGE_KEY PATH="$1/bin:${PATH}" \
    DOCKER_HOST=unix:///nonexistent-desktop.sock WARDYN_MANAGED_DIR="$2" timeout 30 "${DESK}/wardyn-desktop.sh" "$3" > "${LOG:-$1/out.log}" 2>&1
}

# ── sign-in never starts on the demo admin token ────────────────────────────
token=0123456789abcdef0123456789abcdef
signin() { # ENVELOPE_LINE SECRET_LINE -> 0 when `up` reached compose
  d="$(mktemp -d -p "${WORK}")"; stubs "${d}"; mkdir "${d}/etc"
  printf 'WARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:aa\n%s\n' "$1" > "${d}/etc/wardyn.env"
  chmod 0644 "${d}/etc/wardyn.env"
  echo AGE-SECRET-KEY-1FAKE > "${d}/etc/age.key"
  if [ -n "$2" ]; then echo "$2" > "${d}/etc/secret.env"; chmod 0600 "${d}/etc/secret.env"; fi
  launch "${d}" "${d}/etc" up && grep -q ' up -d ' "${d}/docker.log"
}
for issuer in WARDYN_OIDC_ISSUER=https://idp.example/v2.0 'export WARDYN_OIDC_ISSUER="https://idp.example/v2.0"'; do
  for secret in '' WARDYN_OIDC_CLIENT_SECRET=s3cret WARDYN_ADMIN_TOKEN=demo-admin-token "WARDYN_ADMIN_TOKEN=${token%?}"; do
    if signin "${issuer}" "${secret}"; then fail "'${issuer}' started with secret.env '${secret}'"; fi
    grep -q 'sign-in (WARDYN_OIDC_ISSUER)' "${d}/out.log" || fail "'${issuer}' with secret.env '${secret}' was refused without naming why: $(last "${d}/out.log")"
    if grep -q ' up -d ' "${d}/docker.log"; then fail "'${issuer}' with secret.env '${secret}' reached compose up"; fi
  done
  signin "${issuer}" "WARDYN_ADMIN_TOKEN=${token}" || fail "'${issuer}' with a real admin token was refused: $(last "${d}/out.log")"
done
if signin '# envelope' WARDYN_OIDC_ISSUER=https://idp.example/v2.0; then fail "an issuer from secret.env started with no admin token"; fi
for secret in '' WARDYN_ADMIN_TOKEN=demo-admin-token; do
  signin WARDYN_LOCAL_MODE=false "${secret}" || fail "local mode off with secret.env '${secret}' no longer starts: $(last "${d}/out.log")"
  grep -q 'WARDYN_ADMIN_TOKEN is the published demo token' "${d}/out.log" || fail "local mode off with secret.env '${secret}' did not name the demo admin token"
done
for quiet in "WARDYN_LOCAL_MODE=false|WARDYN_ADMIN_TOKEN=${token}" 'WARDYN_LOCAL_MODE=true|'; do
  signin "${quiet%%|*}" "${quiet#*|}" || fail "${quiet} did not start: $(last "${d}/out.log")"
  if grep -q 'published demo token' "${d}/out.log"; then fail "${quiet} was warned about the demo admin token"; fi
done
signin WARDYN_LOCAL_MODE=true '' || fail "local mode now needs an admin token: $(last "${d}/out.log")"
signin WARDYN_OIDC_ISSUER= '' || fail "an empty issuer now needs an admin token: $(last "${d}/out.log")"
echo "test-desktop-install: sign-in refuses the demo admin token PASS"

# ── the envelope reader ─────────────────────────────────────────────────────
# member_mode LINES — which way the launcher reads WARDYN_USER_DESKTOP from an envelope of these lines, no secret.env.
member_mode() {
  if signin "$(printf '%b' "$1")" ''; then echo off; elif grep -q 'secret.env not found' "${d}/out.log"; then echo on; else echo "died: $(last "${d}/out.log")"; fi
}
# Read as compose reads it: nothing inside another key's quoted value is an assignment, whatever lines it spans, and
# the last assignment wins.
while IFS='|' read -r want lines; do
  got="$(member_mode "${lines}")"
  [ "${got}" = "${want}" ] || fail "envelope '${lines}' was read as '${got}', want ${want}"
done <<'CASES'
on|WARDYN_USER_DESKTOP=true\nBANNER="a\nWARDYN_USER_DESKTOP=false\n"
on|WARDYN_USER_DESKTOP=true\nBANNER='a\nWARDYN_USER_DESKTOP=false\n' # end
on|FOO="a\n#" WARDYN_USER_DESKTOP=true
on|FOO="a\nsays \\"no\\"\nWARDYN_USER_DESKTOP=false"\nWARDYN_USER_DESKTOP=true
off|BANNER="a\nWARDYN_USER_DESKTOP=true\n"
on|BANNER="one line"\nWARDYN_USER_DESKTOP=true
on|WARDYN_USER_DESKTOP=false\nWARDYN_USER_DESKTOP=true
off|WARDYN_USER_DESKTOP=true\nWARDYN_USER_DESKTOP=false
off|WARDYN_USER_DESKTOP_X=true
off|EXAMPLE=1 # set WARDYN_USER_DESKTOP later
on|\tWARDYN_USER_DESKTOP\t=\ttrue\t
on|export WARDYN_USER_DESKTOP: true
on|WARDYN_USER_DESKTOP=true\r\nEXAMPLE=1\r
CASES
got="$(member_mode "WARDYN_USER_DESKTOP='tr\\\\'ue'")"
case "${got}" in *"sets WARDYN_USER_DESKTOP to a single-quoted value with"*) ;; *) fail "an escaped quote inside a single-quoted value was read as '${got}'" ;; esac
got="$(member_mode "WARDYN_USER_DESKTOP='\ntrue'")"
case "${got}" in *"opens a quoted WARDYN_USER_DESKTOP value"*) ;; *) fail "a single quote left open by WARDYN_USER_DESKTOP was read as '${got}'" ;; esac
if signin "$(printf 'WARDYN_USER_DESKTOP=true\nWARDYN_ADMIN_TOKEN=demo-admin-token\nNOTE="\nWARDYN_ADMIN_TOKEN=%s"' "${token}")" '# no token'; then fail "member mode took its admin token from inside another key's quoted value"; fi
# The envelope ships readable by every account; one the launcher takes the admin token from does not stay so.
signin "$(printf 'WARDYN_USER_DESKTOP=true\nWARDYN_ADMIN_TOKEN=%s' "${token}")" '# no token' || fail "an admin token in the envelope was refused: $(last "${d}/out.log")"
[ -z "$(find "${d}/etc/wardyn.env" -perm -004)" ] || fail "an envelope carrying the admin token stayed readable by every account"
grep -q 'carries WARDYN_ADMIN_TOKEN' "${d}/out.log" || fail "the launcher did not say that the envelope's admin token was readable"
signin WARDYN_USER_DESKTOP=true "WARDYN_ADMIN_TOKEN=${token}" || fail "a token in secret.env was refused: $(last "${d}/out.log")"
[ -n "$(find "${d}/etc/wardyn.env" -perm -004)" ] || fail "an envelope with no admin token in use lost its 0644 mode"
echo "test-desktop-install: the envelope is read as compose reads it PASS"

# ── a first install with Docker stopped is finished by the converge job ─────
enrol() { # DIR — install.sh, its system paths under DIR
  env -u DOCKER_HOST -u WARDYN_DOCKER_SOCK STUB_ROOT=1 PATH="$1/bin:${PATH}" WARDYN_INSTALL_IMAGE="ghcr.io/example/wardynd@sha256:bb" \
    timeout 30 bash "$1/deploy/desktop/install.sh" > "${LOG:-$1/out.log}" 2>&1
}
scratch_install() { # DIR — a copy of install.sh and what it needs, its system paths under DIR
  stubs "$1"
  mkdir -p "$1/deploy/desktop" "$1/scripts/lib" "$1/etc/systemd/system" "$1/etc/logrotate.d" "$1/var/log" "$1/var/run"
  cp "${DESK}"/wardyn* "${DESK}"/docker-compose*.yaml "$1/deploy/desktop/"; cp -R "${DESK}/../compose" "$1/deploy/"; cp "${ROOT}/scripts/lib/common.sh" "$1/scripts/lib/"
  sed -e "s#/etc/#$1/etc/#g" -e "s#/var/log/#$1/var/log/#g" -e "s#/var/run/#$1/var/run/#g" "${DESK}/install.sh" > "$1/deploy/desktop/install.sh"
  if grep -nE "(^|[^a-zA-Z0-9./_-])/(etc|var)/" "$1/deploy/desktop/install.sh"; then fail "the scratch copy of install.sh still names a system path"; fi
}
for cause in stopped no-image; do
  d="${WORK}/enrol-${cause}"; scratch_install "${d}"
  managed="${d}/etc/wardyn"
  echo "${cause}" > "${d}/docker-is"
  if enrol "${d}"; then fail "install.sh (${cause}) exited 0 with no age.key"; fi
  grep -q 'enrolment is INCOMPLETE' "${d}/out.log" || fail "install.sh (${cause}) did not say the enrolment is incomplete: $(last "${d}/out.log" 3)"
  if grep -q 'install.sh: done' "${d}/out.log"; then fail "install.sh (${cause}) reported done"; fi
  grep -qx 'enable --now wardyn.timer' "${d}/systemctl.log" || fail "install.sh (${cause}) registered no converge job, so starting Docker later recovers nothing"
  [ ! -e "${managed}/age.key" ] || fail "install.sh (${cause}) left an age.key: $(cat "${managed}/age.key")"

  # The converge tick: still incomplete while the cause lasts, then minted with the same image and up.
  printf 'WARDYN_LOCAL_MODE=true\n' > "${managed}/wardyn.env"
  if launch "${d}" "${managed}" up; then fail "the converge job (${cause}) went on with no age.key"; fi
  if launch "${d}" "${managed}" down; then fail "down (${cause}) went on with no age.key"; fi
  [ ! -e "${managed}/age.key" ] || fail "the converge job (${cause}) wrote an age.key it did not mint"
  echo up > "${d}/docker-is"; : > "${d}/docker.log"
  launch "${d}" "${managed}" up || fail "the converge job (${cause}) did not finish the enrolment: $(last "${d}/out.log" 3)"
  grep -qx 'run --rm ghcr.io/example/wardynd@sha256:bb -gen-age-key' "${d}/docker.log" || fail "the retry did not mint with the image install.sh was given: $(grep '^run' "${d}/docker.log")"
  grep -qx AGE-SECRET-KEY-1STUB "${managed}/age.key" || fail "the retry wrote no age.key"
  [ "$(stat -c %a "${managed}/age.key" 2>/dev/null || stat -f %Lp "${managed}/age.key")" = 600 ] || fail "the retry's age.key is not 0600"
  grep -q ' up -d ' "${d}/docker.log" || fail "the retry minted a key and did not bring the stack up"

  # A killed mint's temporary is removed by the next run, of either script; a file that is not one stays.
  : > "${managed}/age.key.backup"
  : > "${managed}/age.key.tmp.Stale1"
  launch "${d}" "${managed}" up || fail "the converge job failed beside a stale temporary: $(last "${d}/out.log" 3)"
  [ ! -e "${managed}/age.key.tmp.Stale1" ] || fail "the converge job kept a killed mint's temporary"
  : > "${managed}/age.key.tmp.Stale2"
  enrol "${d}" || fail "install.sh failed beside a stale temporary: $(last "${d}/out.log" 3)"
  [ ! -e "${managed}/age.key.tmp.Stale2" ] || fail "install.sh kept a killed mint's temporary"
  [ -e "${managed}/age.key.backup" ] || fail "the cleanup removed a file that is not a temporary"

  # A key lost later is never replaced by the job: that would orphan every stored secret.
  mv "${managed}/age.key" "${d}/lost.key"
  if launch "${d}" "${managed}" up; then fail "the converge job replaced an age.key that was lost after enrolment"; fi
  [ ! -e "${managed}/age.key" ] || fail "the converge job minted a new age.key over a lost one"
  enrol "${d}" || fail "install.sh run again with Docker up failed: $(last "${d}/out.log" 3)"
  { [ -s "${managed}/age.key" ] && [ ! -e "${managed}/age.key.pending" ]; } || fail "install.sh run again left no key, or its pending marker"
done
echo "test-desktop-install: enrolment with Docker stopped PASS"

# ── root's converge job never runs files another account can write ──────────
# This scratch bundle belongs to the account running the test, as a home checkout does to its owner.
d="${WORK}/home-checkout"; scratch_install "${d}"; unit="${d}/etc/systemd/system/wardyn.service"; copies="${d}/etc/wardyn/bundle"
enrol "${d}" || fail "install.sh from a home checkout failed: $(last "${d}/out.log" 3)"
registered() { sed -n 's#^ExecStart=\(.*\)/deploy/desktop/wardyn-desktop.sh up$#\1#p' "${unit}"; }
copy="$(registered)"
[ "${copy%/*}" = "${copies}" ] || fail "the converge job from a home checkout runs $(grep '^ExecStart=' "${unit}")"
printf 'WARDYN_LOCAL_MODE=true\n' > "${d}/etc/wardyn/wardyn.env"
DESK="${copy}/deploy/desktop" launch "${d}" "${d}/etc/wardyn" up || fail "the copied launcher does not start the stack: $(last "${d}/out.log" 3)"
grep -q -- "-f ${copy}/deploy/desktop/docker-compose.yaml .* up -d " "${d}/docker.log" || fail "the copied launcher used another compose file: $(grep ' up -d ' "${d}/docker.log")"
echo '# updated' >> "${d}/deploy/desktop/wardyn-desktop.sh"
# Stopped at any step before the job is registered again, the job still runs the whole copy it had.
for step in cp chown chmod sed mv; do
  real="$(command -v "${step}")"; cp "${d}/bin/chown" "${d}/chown.stub"
  printf '#!/usr/bin/env bash\ncase "$*" in *wardyn/bundle/*|*wardyn.service.new*|*__WARDYN_DESKTOP_SH__*) kill -9 "$PPID"; exit 1 ;; esac\nexec "%s" "$@"\n' "${real}" > "${d}/bin/${step}"; chmod +x "${d}/bin/${step}"
  if { enrol "${d}"; } 2>/dev/null; then fail "install.sh was not stopped at ${step}"; fi
  if [ "${step}" = chown ]; then cp "${d}/chown.stub" "${d}/bin/chown"; else rm "${d}/bin/${step}"; fi
  { [ "$(registered)" = "${copy}" ] && [ -x "${copy}/deploy/desktop/wardyn-desktop.sh" ] && [ -e "${copy}/scripts/lib/common.sh" ]; } || fail "a run stopped at ${step} left the converge job with: $(registered)"
done
if grep -q '^# updated' "${copy}/deploy/desktop/wardyn-desktop.sh"; then fail "an edit to the checkout reached the files root runs"; fi
# kept COPY… — the copies are exactly these. The one the job ran until now stays, for a converge still running it.
kept() { [ "$(printf '%s\n' "${copies}"/* | sort)" = "$(printf '%s\n' "$@" | sort)" ]; }
previous="${copy}"
enrol "${d}" || fail "install.sh run again from a home checkout failed: $(last "${d}/out.log" 3)"
copy="$(registered)"
[ "${copy}" != "${previous}" ] || fail "install.sh run again registered no new copy"
kept "${previous}" "${copy}" || fail "want the registered copy and the one it replaced, got: $(echo "${copies}"/*)"
oldest="${previous}"; previous="${copy}"
enrol "${d}" || fail "a third install.sh failed: $(last "${d}/out.log" 3)"
copy="$(registered)"
{ kept "${previous}" "${copy}" && [ ! -e "${oldest}" ]; } || fail "an older copy was not removed: $(echo "${copies}"/*)"
grep -q '^# updated' "${copy}/deploy/desktop/wardyn-desktop.sh" || fail "install.sh run again did not update the copy"
# One run waits right after it registered its copy, before it removes the others. Another cannot take over meanwhile.
uninstall() { STUB_ROOT=1 PATH="${d}/bin:${PATH}" timeout 30 bash "${d}/deploy/desktop/install.sh" --uninstall > "$1" 2>&1; }
cp "${d}/bin/systemctl" "${d}/systemctl.stub"
printf '#!/usr/bin/env bash\n[ "$STUB_WHO $1" != "first enable" ] || { : > "%s/waiting"; for _ in $(seq 200); do [ ! -e "%s/go-on" ] || break; sleep 0.1; done; }\nexec "%s/systemctl.stub" "$@"\n' "${d}" "${d}" "${d}" > "${d}/bin/systemctl"
previous="${copy}"
STUB_WHO=first LOG="${d}/first.log" enrol "${d}" & pid=$!
for _ in $(seq 200); do [ ! -e "${d}/waiting" ] || break; sleep 0.1; done
[ -e "${d}/waiting" ] || fail "the first run never registered the job: $(last "${d}/first.log" 3)"
copy="$(registered)"
if STUB_WHO=second enrol "${d}"; then fail "a second install.sh ran while the first was working"; fi
grep -q 'another run of this installer' "${d}/out.log" || fail "the second install.sh did not say why it stopped: $(last "${d}/out.log" 3)"
if STUB_WHO=second uninstall "${d}/out.log"; then fail "an uninstall ran while install.sh was working"; fi
: > "${d}/go-on"; wait "${pid}" || fail "the first run failed: $(last "${d}/first.log" 3)"
{ [ "$(registered)" = "${copy}" ] && kept "${previous}" "${copy}" && [ -x "${copy}/deploy/desktop/wardyn-desktop.sh" ]; } || fail "overlapping runs left the job with $(registered), and the copies $(echo "${copies}"/*)"
[ -z "$(ls "${d}/var/run")" ] || fail "a finished run left $(ls "${d}/var/run")"
STUB_WHO=third uninstall "${d}/out.log" || fail "uninstall failed: $(last "${d}/out.log" 3)"
{ [ ! -e "${copies}" ] && [ -s "${d}/etc/wardyn/age.key" ]; } || fail "uninstall left the copy, or removed the key"
# A bundle that is root's alone (find reports nothing) is run where it is.
d="${WORK}/root-bundle"; scratch_install "${d}"; printf '#!/bin/sh\n' > "${d}/bin/find"; chmod +x "${d}/bin/find"
enrol "${d}" || fail "install.sh from a root-owned bundle failed: $(last "${d}/out.log" 3)"
grep -qx "ExecStart=${d}/deploy/desktop/wardyn-desktop.sh up" "${d}/etc/systemd/system/wardyn.service" || fail "a root-owned bundle was not registered in place"
[ ! -e "${d}/etc/wardyn/bundle" ] || fail "a root-owned bundle was copied"
echo "test-desktop-install: the converge job runs root-owned files PASS"

# ── install.sh and the converge job mint at the same time ───────────────────
# Both find no key and both get one. The first to save it wins, and the other uses that one.
for loser in install converge; do
  winner=converge; [ "${loser}" = converge ] && winner=install
  d="${WORK}/overlap-${loser}"; scratch_install "${d}"; managed="${d}/etc/wardyn"
  mkdir "${managed}"; printf 'WARDYN_LOCAL_MODE=true\n' > "${managed}/wardyn.env"
  echo ghcr.io/example/wardynd@sha256:bb > "${managed}/age.key.pending"
  echo "${loser}" > "${d}/loser"
  mint() { case "$1" in install) STUB_WHO=install LOG="${d}/install.log" enrol "${d}" ;; converge) STUB_WHO=converge LOG="${d}/converge.log" launch "${d}" "${managed}" up ;; esac; }
  mint "${loser}" & pid=$!
  mint "${winner}" || fail "the ${winner} that minted first failed: $(last "${d}/${winner}.log" 3)"
  [ -e "${d}/began-${loser}" ] || fail "the ${loser} never began its mint, so nothing overlapped: $(last "${d}/${loser}.log" 3)"
  : > "${d}/winner-done"
  wait "${pid}" || fail "the ${loser} that minted second failed: $(last "${d}/${loser}.log" 3)"
  [ "$(cat "${managed}/age.key")" = "AGE-SECRET-KEY-1STUB${winner}" ] || fail "the ${loser}'s mint replaced the ${winner}'s key: $(cat "${managed}/age.key")"
  [ "$(cat "${d}/started-with")" = "AGE-SECRET-KEY-1STUB${winner}" ] || fail "the stack started with '$(cat "${d}/started-with")', not the saved key of the ${winner}"
  [ "$(cd "${managed}" && echo age.key*)" = age.key ] || fail "an overlap left more than the key: $(cd "${managed}" && echo age.key*)"
done
# A key the job saves while install.sh finds no Docker leaves no marker, which would let the job replace a lost key.
d="${WORK}/overlap-stopped"; scratch_install "${d}"
printf '#!/usr/bin/env bash\n[ "$1" != info ] || { echo AGE-SECRET-KEY-1STUBconverge > "%s/etc/wardyn/age.key"; exit 1; }\n' "${d}" > "${d}/bin/docker"
enrol "${d}" || fail "install.sh failed although the converge job had saved the key: $(last "${d}/out.log" 3)"
[ "$(cd "${d}/etc/wardyn" && echo age.key*)" = age.key ] || fail "install.sh left a pending marker beside the converge job's key"
# A key install.sh saves after the job has looked for one, and before the job mints, is the one the stack starts with.
d="${WORK}/overlap-early"; stubs "${d}"; mkdir "${d}/etc"; printf 'WARDYN_LOCAL_MODE=true\n' > "${d}/etc/wardyn.env"
echo ghcr.io/example/wardynd@sha256:bb > "${d}/etc/age.key.pending"
mv "${d}/bin/docker" "${d}/bin/docker.stub"
printf '#!/usr/bin/env bash\n[ "$1" != info ] || { echo AGE-SECRET-KEY-1STUBinstall > "%s/etc/age.key"; rm -f "%s/etc/age.key.pending"; }\nexec "%s/bin/docker.stub" "$@"\n' "${d}" "${d}" "${d}" > "${d}/bin/docker"; chmod +x "${d}/bin/docker"
launch "${d}" "${d}/etc" up || fail "the converge job failed on a key install.sh had just saved: $(last "${d}/out.log" 3)"
[ "$(cat "${d}/started-with")" = AGE-SECRET-KEY-1STUBinstall ] || fail "the stack started with '$(cat "${d}/started-with")', not the key install.sh had just saved"
# Nothing already at the name is replaced: a dangling link, an empty file, a directory.
d="${WORK}/in-the-way"; stubs "${d}"; mkdir "${d}/keys" "${d}/keys/dir"
ln -s "${d}/nowhere" "${d}/keys/link"; : > "${d}/keys/empty"
for name in link empty dir; do
  rc=0; PATH="${d}/bin:${PATH}" bash -c '. "$1"; wardyn_mint_age_key image "$2"' _ "${ROOT}/scripts/lib/common.sh" "${d}/keys/${name}" 2> "${d}/out.log" || rc=$?
  { [ "${rc}" = 2 ] && grep -q 'No key was saved' "${d}/out.log"; } || fail "a mint onto a ${name} exited ${rc}, want 2 and the reason: $(last "${d}/out.log")"
done
{ [ -L "${d}/keys/link" ] && [ ! -e "${d}/nowhere" ] && [ ! -s "${d}/keys/empty" ] && [ -z "$(ls "${d}/keys/dir")" ]; } || fail "a mint changed what was already at the key's name"
[ "$(ls "${d}/keys" | tr '\n' ' ')" = 'dir empty link ' ] || fail "a refused mint left a file behind: $(ls "${d}/keys")"
# Neither script takes a directory at the name for a saved key.
d="${WORK}/dir-key"; scratch_install "${d}"; mkdir -p "${d}/etc/wardyn/age.key"; printf 'WARDYN_LOCAL_MODE=true\n' > "${d}/etc/wardyn/wardyn.env"
if enrol "${d}"; then fail "install.sh took a directory at age.key for the key"; fi
[ -e "${d}/etc/wardyn/age.key.pending" ] || fail "install.sh with a directory at age.key left no pending marker"
if launch "${d}" "${d}/etc/wardyn" up; then fail "the converge job took a directory at age.key for the key"; fi
echo "test-desktop-install: overlapping mints keep one key PASS"

# ── --rpm builds an .rpm or fails ───────────────────────────────────────────
# A PATH with this host's tools but no dpkg-deb, and a docker that writes the .rpm unless told not to.
p="${WORK}/pkg"; mkdir -p "${p}/bin" "${p}/out"
for tool in bash sh env git tar gzip sed find grep awk mktemp mkdir chmod basename dirname ls head cat rm; do
  ln -s "$(command -v "${tool}")" "${p}/bin/${tool}"
done
cat > "${p}/bin/go" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  env) echo amd64 ;;
  build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; exit 0; }; shift; done ;;
esac
STUB
cat > "${p}/bin/docker" <<STUB
#!/usr/bin/env bash
for a in "\$@"; do case "\$a" in *:/src/wardyn-desktop.spec:ro) cat "\${a%:/src/*}" > "${p}/spec" ;; esac; done
[ -e "${p}/no-rpm" ] || echo rpm > "${p}/out/wardyn-desktop-0.0.0~test-1.x86_64.rpm"
STUB
chmod +x "${p}/bin/go" "${p}/bin/docker"
package() { PATH="${p}/bin" "${ROOT}/scripts/build-desktop-package.sh" --version 0.0.0-test --out "${p}/out" "$@" > "${p}/log" 2>&1; }
package || fail "the tarball build failed on a host with no dpkg-deb: $(last "${p}/log" 3)"
package --rpm || fail "--rpm failed on a host with docker and no dpkg-deb: $(last "${p}/log" 3)"
[ -s "${p}/out/wardyn-desktop-0.0.0~test-1.x86_64.rpm" ] || fail "--rpm on a host with no dpkg-deb exited 0 without an .rpm: $(last "${p}/log" 3)"
: > "${p}/no-rpm"
if package --rpm; then fail "--rpm exited 0 on an earlier build's .rpm"; fi
grep -q 'rpm build failed' "${p}/log" || fail "--rpm with no .rpm built failed without saying so: $(last "${p}/log" 3)"
# The .rpm's post-install passes install.sh's status on, so rpm reports a failed enrolment.
post="$(sed -n '/^%post$/,/^%preun$/p' "${p}/spec" | grep -v '^[#%]' | sed '/^$/d')"
[ "${post}" = /usr/local/lib/wardyn/deploy/desktop/install.sh ] || fail "the .rpm %post hides install.sh's status: ${post}"
echo "test-desktop-install: --rpm PASS"

# ── the .deb takes the stack down on a removal, never on an upgrade ─────────
# A dpkg-deb that only keeps the prerm; the installer it names is a stub, never the one on this host.
printf '%s\n' '#!/bin/sh' 'exec "$@"' > "${p}/bin/fakeroot"
printf '%s\n' '#!/usr/bin/env bash' "[ \"\$1\" != --build ] || { cat \"\$2/DEBIAN/prerm\" > '${p}/prerm'; : > \"\$3\"; }" > "${p}/bin/dpkg-deb"
printf '%s\n' '#!/bin/sh' "echo \"\$*\" >> '${p}/uninstalls'" > "${p}/stub-install.sh"
chmod +x "${p}/bin/fakeroot" "${p}/bin/dpkg-deb" "${p}/stub-install.sh"
for tool in du cut chmod; do [ -e "${p}/bin/${tool}" ] || ln -s "$(command -v "${tool}")" "${p}/bin/${tool}"; done
rm -f "${p}/no-rpm" "${p}/prerm"
package || true
[ -s "${p}/prerm" ] || fail "no .deb prerm was built: $(last "${p}/log" 3)"
sed "s|/usr/local/lib/wardyn/deploy/desktop/install.sh|${p}/stub-install.sh|g" "${p}/prerm" > "${p}/prerm.test"
! grep -q /usr/local "${p}/prerm.test" || fail "the prerm still names a path on this host"
for row in 'upgrade 0.0.1|0' 'failed-upgrade 0.0.1|0' 'remove|1' 'remove in-favour other 1|1' 'deconfigure in-favour other 1|1'; do
  : > "${p}/uninstalls"
  # shellcheck disable=SC2086 # the arguments dpkg gives a prerm
  sh "${p}/prerm.test" ${row%|*} || fail "the .deb prerm failed on: ${row%|*}"
  [ "$(grep -cx -- --uninstall "${p}/uninstalls" || true)" = "${row#*|}" ] || fail "the .deb prerm on '${row%|*}' ran: $(cat "${p}/uninstalls")"
done
echo "test-desktop-install: .deb prerm PASS"

echo "test-desktop-install: self-test PASS"
