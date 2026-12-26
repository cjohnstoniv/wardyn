#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Upgrade-path cases for the root install.sh, run on the stub toolchain in scripts/install-sh-test-stubs.sh
# (no docker, no network, no root), beside scripts/test-install-sh-trust.sh:
#   T10b-d  the WARDYN_AGENT_IMAGES merge with a trailing comment, a quoted value and a value that is no object
#   T10f    keys written after `export` are read and replaced in place
#   T12b    a commented-out WARDYN_SSH_LISTEN is not turned back on
#   T17/*   the downgrade refusal without the .env header, with custom tags and quoted pins
#   T18b-d  a failed image pull puts .env and docker-compose.yaml back, keeps a copy it cannot put back,
#           and does not claim a restore when there was no compose file
#   T18e-f  a compose download cut short changes nothing, and a failure after the swap puts both files back
#   T19*    the database password is set in the database before .env records it, and never half-set
#   T19e-g  a run stopped at any step of that change is finished by the next one, and two runs never overlap
#   T20     a wardynd or proxy pin on another registry is kept
#   T20b-c  after that, the installed version is the kept daemon's until its pin changes
# Exit 0 = every case held, 1 = at least one failed.
set -u

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL="${ROOT}/install.sh"
[ -f "${INSTALL}" ] || { echo "install.sh not found at ${INSTALL}" >&2; exit 2; }

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
FAILED=()
PASSED=()
SKIPPED=()

pass() { PASSED+=("$1"); echo "PASS  $1"; }
fail() { FAILED+=("$1"); echo "FAIL  $1 — $2"; }
skip() { SKIPPED+=("$1"); echo "SKIP  $1 — $2"; }

# shellcheck source=install-sh-test-stubs.sh
source "${ROOT}/scripts/install-sh-test-stubs.sh"

# A trailing inline comment on the map line is not part of the map: the merge must still see an object,
# not read the line as malformed and replace the operator's rows with the published three.
t="T10b upgrade merges WARDYN_AGENT_IMAGES when the line ends in an inline comment"
d="${WORK}/t10b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' \
  'WARDYN_AGENT_IMAGES={"claude-code":"registry.corp.example/team/agent-claude-code:1","vscode":"registry.corp.example/wardyn/agent-vscode:2.1"} # ours'
if run_install "${d}/bin" "${d}/home"; then
  v="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
  if [[ "${v}" != *'"vscode":"registry.corp.example/wardyn/agent-vscode:2.1"'* ]]; then
    fail "${t}" "the operator's vscode image was deleted: ${v}"
  elif [[ "${v}" != *'"claude-code":"registry.corp.example/team/agent-claude-code:1"'* ]]; then
    fail "${t}" "the operator's claude-code pin was replaced: ${v}"
  elif ls -a "${d}/home/.wardyn" | grep -q 'prev'; then
    fail "${t}" "the upgrade left its safety copies behind: $(ls -a "${d}/home/.wardyn" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# …and the same when the value is quoted, which compose accepts with a comment after the closing quote.
t="T10c upgrade merges a quoted WARDYN_AGENT_IMAGES followed by a comment and keeps its custom row"
d="${WORK}/t10c"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' \
  "WARDYN_AGENT_IMAGES='{\"custom\":\"local/tool:1\",\"codex-cli\":\"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.5\"}' # keep"
if run_install "${d}/bin" "${d}/home"; then
  v="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
  if [[ "${v}" != *'"custom":"local/tool:1"'* ]]; then
    fail "${t}" "the operator's custom row was deleted: ${v}"
  elif [[ "${v}" != *'"codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.6"'* ]]; then
    fail "${t}" "codex-cli was not bumped: ${v}"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# A value that is not a JSON object is left exactly as written, not replaced by the published rows.
t="T10d upgrade leaves a WARDYN_AGENT_IMAGES that is not a JSON object untouched"
d="${WORK}/t10d"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_AGENT_IMAGES=claude-code=local/agent:1'
if run_install "${d}/bin" "${d}/home"; then
  v="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
  if [ "${v}" = "claude-code=local/agent:1" ]; then pass "${t}"; else fail "${t}" "the value was rewritten: ${v}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# A double-quoted map carries backslash escapes that install.sh does not decode. Merging into the escaped text
# would add a second copy of an existing key, so the line is left exactly as written and the message names it.
for row in 'existing key|{\"codex-cli\":\"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.5\"}' \
           'custom row|{\"custom\":\"local/tool:1\",\"codex-cli\":\"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.5\"}'; do
  label="${row%%|*}"; map="${row#*|}"
  t="T10e upgrade leaves a double-quoted WARDYN_AGENT_IMAGES (${label}) exactly as written and names the key"
  d="${WORK}/t10e-${label// /-}"; line="WARDYN_AGENT_IMAGES=\"${map}\" # keep"
  upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' "${line}"
  if run_install "${d}/bin" "${d}/home"; then
    if [ "$(grep -c '^WARDYN_AGENT_IMAGES=' "${d}/home/.wardyn/.env")" != 1 ] || ! grep -qxF "${line}" "${d}/home/.wardyn/.env"; then
      fail "${t}" "the line changed: $(grep '^WARDYN_AGENT_IMAGES=' "${d}/home/.wardyn/.env" | tr '\n' ' ')"
    elif ! grep -q 'WARDYN_AGENT_IMAGES in .* backslash escapes' "${d}/home/install.out"; then
      fail "${t}" "no message naming WARDYN_AGENT_IMAGES: $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"
    else pass "${t}"; fi
  else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi
done

t="T10e2 upgrade appends beside a last line that has no newline, not onto it"
d="${WORK}/t10e2"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_NS=wardyn'
printf '%s' "$(cat "${d}/home/.wardyn/.env")" > "${d}/home/.wardyn/.env"
if run_install "${d}/bin" "${d}/home"; then
  if grep -qx 'WARDYN_NS=wardyn' "${d}/home/.wardyn/.env" && grep -qx 'WARDYN_SSH_LISTEN=:2222' "${d}/home/.wardyn/.env"; then pass "${t}"
  else fail "${t}" "a setting was glued onto the last line: $(grep -c . "${d}/home/.wardyn/.env") lines"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# compose reads `export KEY=value`, `KEY = value` and `KEY: value` too. Such a line must be the one read and
# replaced: a second line appended after it would win, dropping the operator's rows.
t="T10f upgrade reads and replaces keys written after export, with spaces or with a colon"
d="${WORK}/t10f"; upgrade_fixture "${d}" 'export WARDYN_UP_PORT="8097"' 'export WARDYN_SSH_ADVERTISE=127.0.0.1:2299' 'WARDYN_SSH_LISTEN = ' \
  'export WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.5' 'WARDYN_PROXY_IMAGE: ghcr.io/cjohnstoniv/wardyn-proxy:0.6.5' \
  "export WARDYN_AGENT_IMAGES='{\"custom\":\"local/tool:1\",\"codex-cli\":\"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.5\"}'"
if run_install "${d}/bin" "${d}/home" WARDYN_BUILD_CLAUDE_IMAGE=yes; then
  env="${d}/home/.wardyn/.env"; bad=""
  for k in WARDYND_IMAGE PROXY_IMAGE AGENT_IMAGES SSH_ADVERTISE SSH_LISTEN UP_PORT; do
    [ "$(grep -c "WARDYN_${k}" "${env}")" = 1 ] || bad="${bad} WARDYN_${k}"
  done
  if [ -n "${bad}" ]; then fail "${t}" "a second line was added for:${bad}"
  elif ! grep -qx 'export WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.6' "${env}" || ! grep -qx 'WARDYN_PROXY_IMAGE=ghcr.io/cjohnstoniv/wardyn-proxy:0.6.6' "${env}"; then
    fail "${t}" "the image pins were not bumped in place: $(grep _IMAGE= "${env}" | tr '\n' ' ')"
  elif ! grep 'export WARDYN_AGENT_IMAGES=' "${env}" | grep '"custom":"local/tool:1"' | grep -q 'agent-codex-cli:0.6.6'; then
    fail "${t}" "the image map was not merged: $(grep AGENT_IMAGES "${env}")"
  elif ! grep 'export WARDYN_AGENT_IMAGES=' "${env}" | grep -q '"claude-code":"wardyn/agent-claude-code:local"'; then
    fail "${t}" "the Claude image it built was not pinned: $(grep AGENT_IMAGES "${env}")"
  elif ! grep -q '127.0.0.1:8097' "${d}/home/install.out"; then fail "${t}" "the banner does not name the exported, quoted port"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# `ps` shows every local user the arguments of a command, so a value written to .env never is one.
t="T10g the new admin token is not in awk's arguments"
d="${WORK}/t10g"; upgrade_fixture "${d}" 'export WARDYN_ADMIN_TOKEN=change-me'
printf '%s\n' '#!/bin/sh' "printf '%s\\n' \"\$@\" >> '${d}/awk-args'" "exec '$(command -v awk)' \"\$@\"" > "${d}/bin/awk"; chmod +x "${d}/bin/awk"
if run_install "${d}/bin" "${d}/home"; then
  tok="$(sed -n 's/^export WARDYN_ADMIN_TOKEN=//p' "${d}/home/.wardyn/.env")"
  if ! printf '%s' "${tok}" | grep -qE '^[0-9a-f]{48}$'; then fail "${t}" "the token in .env is '${tok}'"
  elif grep -qF "${tok}" "${d}/awk-args"; then fail "${t}" "awk was given the token as an argument"
  elif ! grep -q 'ENV_VALUE' "${d}/awk-args"; then fail "${t}" "awk did not write .env, so this checks nothing"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# An operator who turned the gateway off by commenting the line out must not get it back on an upgrade.
t="T12b upgrade does not re-enable an SSH listener the operator commented out"
d="${WORK}/t12b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' '# WARDYN_SSH_LISTEN=:2222'
if run_install "${d}/bin" "${d}/home"; then
  if grep -qE '^WARDYN_SSH_LISTEN=' "${d}/home/.wardyn/.env"; then
    fail "${t}" "WARDYN_SSH_LISTEN was appended over the commented-out line: $(grep -n WARDYN_SSH_LISTEN "${d}/home/.wardyn/.env" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# The refusal must not depend on the header comment, which the file itself says is safe to edit: with the
# header line gone, the wardynd image pin carries the installed version.
t="T17/header a downgrade is refused when the .env header comment is gone"
d="${WORK}/t17-noheader"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBNEWQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.7.0
EOF
cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh pinned a 0.7.0 install back to 0.6.6 images because line 1 was not the generated header"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" "the refusal still rewrote .env"
else pass "${t}"; fi

# Without the header, only a tag in the release grammar counts as an installed version: a custom date tag is
# skipped, not compared as 2026 > 0, and a quoted pin with a comment after it is read as its bare tag.
t="T17/custom-tag a custom image tag without the header is not read as a version"
d="${WORK}/t17-customtag"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBNEWQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_WARDYND_IMAGE=registry.corp.example/wardynd:2026.01.01-local
EOF
if run_install "${d}/bin" "${d}/home"; then pass "${t}"
else fail "${t}" "refused an upgrade over a custom tag: $(grep -m1 -i downgrade "${d}/home/install.out" || tail -1 "${d}/home/install.out")"; fi

t="T17/quoted-rc a quoted release-candidate pin with a comment, without the header, is still compared"
d="${WORK}/t17-quotedrc"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBNEWQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_WARDYND_IMAGE="ghcr.io/cjohnstoniv/wardynd:0.6.6-rc.2" # pinned by hand
EOF
if run_install "${d}/bin" "${d}/home"; then pass "${t}"   # WARDYN_VERSION=v0.6.6, the final over its own rc
else fail "${t}" "refused the final release over its own release candidate: $(grep -m1 -i downgrade "${d}/home/install.out" || tail -1 "${d}/home/install.out")"; fi

t="T17/quoted-rc-older a quoted rc.2 pin with a comment refuses rc.1 of the same release"
d="${WORK}/t17-quotedrc-older"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBNEWQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_WARDYND_IMAGE="ghcr.io/cjohnstoniv/wardynd:0.6.6-rc.2" # pinned by hand
EOF
if run_install "${d}/bin" "${d}/home" WARDYN_VERSION=v0.6.6-rc.1; then fail "${t}" "moved a 0.6.6-rc.2 install back to 0.6.6-rc.1"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
else pass "${t}"; fi

t="T17/export an exported pin without the header is still compared"
d="${WORK}/t17export"; upgrade_fixture "${d}"
sed -i '1d' "${d}/home/.wardyn/.env"; echo 'export WARDYN_WARDYND_IMAGE=example/wardynd:0.7.0-rc.6' >> "${d}/home/.wardyn/.env"
if run_install "${d}/bin" "${d}/home"; then fail "${t}" "moved a 0.7.0-rc.6 install back to 0.6.6"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
else pass "${t}"; fi

# ── T18b: a failed pull leaves the upgrade as it was ───────────────────────
# The upgrade rewrites the compose file and the .env pins before `docker compose pull`. A pull that failed
# (disk full, rate limit, a mirror without the tag) left .env claiming the new release while the box still
# ran the old containers, and the downgrade refusal then blocked the way back.
t="T18b a failed pull restores .env and docker-compose.yaml and leaves no copies behind"
d="${WORK}/t18b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.5'
: > "${d}/bin/state/pull-fails"
printf 'services: {wardynd: {image: "the v0.6.5 compose file"}}\n' > "${d}/home/.wardyn/docker-compose.yaml"
cp "${d}/home/.wardyn/.env" "${d}/env.before"; cp "${d}/home/.wardyn/docker-compose.yaml" "${d}/compose.before"
env_mode="$(stat -c %a "${d}/home/.wardyn/.env")"; compose_mode="$(stat -c %a "${d}/home/.wardyn/docker-compose.yaml")"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh went on after docker compose pull failed"
elif ! grep -q 'could not pull' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" ".env still names the new release: $(diff "${d}/env.before" "${d}/home/.wardyn/.env" | tr '\n' ' ')"
elif ! cmp -s "${d}/home/.wardyn/docker-compose.yaml" "${d}/compose.before"; then
  fail "${t}" "docker-compose.yaml was left at the new tag's"
elif [ "$(stat -c %a "${d}/home/.wardyn/.env")" != "${env_mode}" ] || [ "$(stat -c %a "${d}/home/.wardyn/docker-compose.yaml")" != "${compose_mode}" ]; then
  fail "${t}" "a restored file's mode changed (.env ${env_mode} -> $(stat -c %a "${d}/home/.wardyn/.env"), compose ${compose_mode} -> $(stat -c %a "${d}/home/.wardyn/docker-compose.yaml"))"
elif ls -a "${d}/home/.wardyn" | grep -q 'prev'; then
  fail "${t}" "a copy was left behind: $(ls -a "${d}/home/.wardyn" | tr '\n' ' ')"
else pass "${t}"; fi

# If the saved .env cannot be put back, the saved copy is the only original left: it must stay, named in the message,
# and the live .env must not be a half-written file.
t="T18c a failed restore keeps the saved copy and says where it is"
d="${WORK}/t18c"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.5'
: > "${d}/bin/state/pull-fails"; : > "${d}/bin/state/mv-fails"
printf 'services: {wardynd: {image: "the v0.6.5 compose file"}}\n' > "${d}/home/.wardyn/docker-compose.yaml"
cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh went on after docker compose pull failed"
else
  kept="$(ls -a "${d}/home/.wardyn" | grep '^\.env\.prev\.' | head -1)"
  if [ -z "${kept}" ]; then
    fail "${t}" "the saved .env was deleted although it could not be put back: $(ls -a "${d}/home/.wardyn" | tr '\n' ' ')"
  elif ! cmp -s "${d}/home/.wardyn/${kept}" "${d}/env.before"; then
    fail "${t}" "the kept copy is not the original .env"
  elif ! grep -q "${kept}" "${d}/home/install.out"; then
    fail "${t}" "the message does not name the kept copy ${kept}: $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"
  elif grep -q '\.env is back as it was' "${d}/home/install.out"; then
    fail "${t}" "claimed .env was restored when it was not"
  else pass "${t}"; fi
fi

# An upgrade that had no docker-compose.yaml must not report one restored: the file this run fetched is removed instead.
t="T18d a failed pull on an upgrade with no old compose file removes the fetched one and does not claim a restore"
d="${WORK}/t18d"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.5'
: > "${d}/bin/state/pull-fails"
cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh went on after docker compose pull failed"
elif [ -e "${d}/home/.wardyn/docker-compose.yaml" ]; then
  fail "${t}" "the compose file fetched for the new tag was left in place"
elif grep -q 'docker-compose.yaml is back as it was' "${d}/home/install.out"; then
  fail "${t}" "claimed a compose file was restored when there was none"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" ".env was not restored"
else pass "${t}"; fi

# A download cut short writes a prefix and fails: the live compose file must never be what it was written to.
# So must a step that fails once the new compose file is in place (here the admin token mint).
for row in 'T18e|a compose download cut short changes nothing|could not fetch the compose file' \
           'T18f|a failure between the compose swap and the pull puts both files back|could not mint an admin token'; do
  IFS='|' read -r id what why <<<"${row}"; t="${id} ${what}"
  d="${WORK}/${id}"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.5'
  if [ "${id}" = T18e ]; then : > "${d}/bin/state/compose-cut"
  else echo 'WARDYN_ADMIN_TOKEN=' >> "${d}/home/.wardyn/.env"; : > "${d}/bin/state/fail-second-run"; echo 1 > "${d}/bin/state/runs"; fi
  printf 'services: {wardynd: {image: "the v0.6.5 compose file"}}\n' > "${d}/home/.wardyn/docker-compose.yaml"
  cp "${d}/home/.wardyn/.env" "${d}/env.before"; cp "${d}/home/.wardyn/docker-compose.yaml" "${d}/compose.before"
  if run_install "${d}/bin" "${d}/home"; then fail "${t}" "install.sh went on"
  elif ! grep -q "${why}" "${d}/home/install.out"; then fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
  elif ! cmp -s "${d}/home/.wardyn/docker-compose.yaml" "${d}/compose.before"; then fail "${t}" "docker-compose.yaml is now: $(cat "${d}/home/.wardyn/docker-compose.yaml")"
  elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then fail "${t}" ".env changed"
  elif [ "$(ls -A "${d}/home/.wardyn" | sort | tr '\n' ' ')" != '.env docker-compose.yaml ' ]; then
    fail "${t}" "something was left behind: $(ls -A "${d}/home/.wardyn" | tr '\n' ' ')"
  else pass "${t}"; fi
done

# An existing data volume keeps the password it was created with, so .env may name a new one only after the running
# database has taken it, and wardynd must not start in between.
for t in "T19a an upgrade sets the database password" "T19b a fresh install sets the database password"; do
  d="${WORK}/${t%% *}"; upgrade_fixture "${d}"; : > "${d}/bin/state/pg-compose"
  [ "${t%% *}" = T19a ] || rm "${d}/home/.wardyn/.env"
  if ! run_install "${d}/bin" "${d}/home" WARDYN_PG_PASSWORD=from-the-shell; then fail "${t}" "install.sh failed: $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; continue; fi
  pw="$(env_val "${d}/home/.wardyn/.env" WARDYN_PG_PASSWORD)"
  steps="$(sed -nE 's/^compose (up|exec|pull).*/\1/p' "${d}/bin/state/compose.log" | tr '\n' ' ')"
  if ! printf '%s' "${pw}" | grep -qE '^[0-9a-f]{48}$'; then fail "${t}" ".env has the password '${pw}'"
  elif [ "$(cat "${d}/bin/state/pg.sql")" != "ALTER ROLE wardyn PASSWORD '${pw}';" ]; then fail "${t}" "the database was sent: $(cat "${d}/bin/state/pg.sql")"
  elif [ "${steps}" != 'pull up exec up ' ]; then fail "${t}" "the steps ran as: ${steps}"
  elif [ "$(stat -c %a "${d}/home/.wardyn/.env")" != 600 ]; then fail "${t}" ".env is mode $(stat -c %a "${d}/home/.wardyn/.env")"
  elif ! run_install "${d}/bin" "${d}/home" || [ "$(grep -c . "${d}/bin/state/pg.sql")" != 1 ] || [ "$(env_val "${d}/home/.wardyn/.env" WARDYN_PG_PASSWORD)" != "${pw}" ]; then
    fail "${t}" "a second run changed the password again"
  else pass "${t}"; fi
done
t="T19c a database that does not take the password leaves .env without one and the stack still starts"
d="${WORK}/t19c"; upgrade_fixture "${d}"; : > "${d}/bin/state/pg-compose"; : > "${d}/bin/state/pg-fails"
printf '#!/bin/sh\n' > "${d}/bin/sleep"; chmod +x "${d}/bin/sleep"
if ! run_install "${d}/bin" "${d}/home"; then fail "${t}" "install.sh failed: $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"
elif grep -q WARDYN_PG_PASSWORD "${d}/home/.wardyn/.env"; then fail "${t}" ".env names a password the database does not have"
elif ! grep -q 'Could not set it' "${d}/home/install.out"; then fail "${t}" "nothing said so"
else pass "${t}"; fi
t="T19d a release whose compose file has no password variable keeps its default"
d="${WORK}/t19d"; upgrade_fixture "${d}"
if ! run_install "${d}/bin" "${d}/home"; then fail "${t}" "install.sh failed"
elif [ -e "${d}/bin/state/pg.sql" ] || grep -q WARDYN_PG_PASSWORD "${d}/home/.wardyn/.env"; then fail "${t}" "the password was changed"
else pass "${t}"; fi

# db_pass STATE: the password the stub database has now. No such line means the one its volume was created with.
db_pass() { sed -n "s/^ALTER ROLE wardyn PASSWORD '\(.*\)';\$/\1/p" "$1/pg.sql" 2>/dev/null | tail -1; }
for sig in KILL TERM 0; do
  for step in pending-before pending-after sql-before sql-after publish-before publish-after; do
    for kind in upgrade fresh; do
      [ "${kind}/${sig}" != fresh/TERM ] && [ "${kind}/${sig}" != fresh/0 ] || continue
      t="T19e a ${kind} install stopped at ${step} (signal ${sig}) is finished by the next run"
      d="${WORK}/t19e-${sig}-${step}-${kind}"; h="${d}/home/.wardyn"; upgrade_fixture "${d}"; : > "${d}/bin/state/pg-compose"
      [ "${kind}" = upgrade ] || rm "${h}/.env"
      printf '#!/bin/sh\n' > "${d}/bin/sleep"; chmod +x "${d}/bin/sleep"
      echo "${step} ${sig}" > "${d}/bin/state/stop-at"
      run_install "${d}/bin" "${d}/home" 2>/dev/null; rc=$?
      cp "${d}/home/install.out" "${d}/first.out"
      db="$(db_pass "${d}/bin/state")"; env="$(env_val "${h}/.env" WARDYN_PG_PASSWORD)"
      if [ -e "${d}/bin/state/stop-at" ] || { [ "${sig}" != 0 ] && [ "${rc}" = 0 ]; }; then fail "${t}" "the run was not stopped (exit ${rc})"; continue; fi
      if [ -n "${env}" ] && [ "${env}" != "${db}" ]; then fail "${t}" ".env has a password the database does not have"; continue; fi
      if [ -n "${db}" ] && [ -z "${env}" ] && [ "$(cat "${h}/.env.pg-password")" != "${db}" ]; then fail "${t}" "the database's password was not kept"; continue; fi
      if [ -e "${h}/.env.pg-password" ] && [ "$(stat -c %a "${h}/.env.pg-password")" != 600 ]; then fail "${t}" "the kept password is mode $(stat -c %a "${h}/.env.pg-password")"; continue; fi
      if ! run_install "${d}/bin" "${d}/home"; then fail "${t}" "the next run failed: $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; continue; fi
      now="$(db_pass "${d}/bin/state")"; env="$(env_val "${h}/.env" WARDYN_PG_PASSWORD)"
      if [ -z "${env}" ] || [ "${env}" != "${now}" ]; then fail "${t}" ".env and the database still differ"
      elif [ -n "${db}" ] && [ "${now}" != "${db}" ]; then fail "${t}" "the next run did not use the password the database already had"
      elif ls -A "${h}" | grep -q 'pg-password\|install-run'; then fail "${t}" "left behind: $(ls -A "${h}" | tr '\n' ' ')"
      elif grep -qF "${env}" "${d}/first.out" "${d}/home/install.out" "${d}/bin/state/compose.log"; then fail "${t}" "the password is in the output or on a command line"
      else pass "${t}"; fi
    done
  done
done

t="T19f a run started while another is working is refused and changes nothing"
d="${WORK}/t19f"; h="${d}/home/.wardyn"; upgrade_fixture "${d}"; : > "${d}/bin/state/pg-compose"; : > "${d}/bin/state/pull-waits"
run_install "${d}/bin" "${d}/home" & first=$!
for _ in $(seq 100); do [ -e "${d}/bin/state/pull-waiting" ] && break; sleep 0.1; done
mkdir "${d}/second"; before="$(ls -A "${h}"; cat "${h}/.env")"
WHOMEX=none run_install "${d}/bin" "${d}/second" WARDYN_HOME="${h}"; rc=$?
after="$(ls -A "${h}"; cat "${h}/.env")"
rm "${d}/bin/state/pull-waits"; wait "${first}"; rc1=$?
if [ "${rc}" = 0 ] || ! grep -q 'another run of this installer' "${d}/second/install.out"; then fail "${t}" "exit ${rc}: $(tail -1 "${d}/second/install.out")"
elif [ "${before}" != "${after}" ]; then fail "${t}" "the refused run changed the install"
elif [ "${rc1}" != 0 ] || [ -z "$(db_pass "${d}/bin/state")" ] || [ "$(env_val "${h}/.env" WARDYN_PG_PASSWORD)" != "$(db_pass "${d}/bin/state")" ]; then fail "${t}" "the first run did not finish: $(tail -1 "${d}/home/install.out")"
else pass "${t}"; fi

t="T19g a leftover run file whose process number now belongs to another program does not block"
d="${WORK}/t19g"; upgrade_fixture "${d}"; echo some-other-program > "${d}/home/.wardyn/.install-run.$$"
if ! run_install "${d}/bin" "${d}/home"; then fail "${t}" "refused: $(tail -1 "${d}/home/install.out")"
elif ls -A "${d}/home/.wardyn" | grep -q install-run; then fail "${t}" "the leftover is still there"
else pass "${t}"; fi

t="T20 an upgrade keeps a wardynd or proxy pin on another registry and says so"
d="${WORK}/t20"; upgrade_fixture "${d}" 'WARDYN_WARDYND_IMAGE="mirror.example/wardynd:0.6.5"' 'WARDYN_PROXY_IMAGE=mirror.example/wardyn-proxy@sha256:aa'
if ! run_install "${d}/bin" "${d}/home"; then fail "${t}" "install.sh failed: $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"
elif ! grep -qx 'WARDYN_WARDYND_IMAGE="mirror.example/wardynd:0.6.5"' "${d}/home/.wardyn/.env" || ! grep -qx 'WARDYN_PROXY_IMAGE=mirror.example/wardyn-proxy@sha256:aa' "${d}/home/.wardyn/.env"; then
  fail "${t}" "a pin changed: $(grep _IMAGE= "${d}/home/.wardyn/.env" | tr '\n' ' ')"
elif [ "$(grep -c 'Kept WARDYN_.*_IMAGE=mirror.example' "${d}/home/install.out")" != 2 ]; then fail "${t}" "the kept pins were not both named"
else pass "${t}"; fi

t="T20b an install that kept an older mirrored wardynd is still that release on the next run"
d="${WORK}/t20b"; h="${d}/home/.wardyn"; upgrade_fixture "${d}" 'WARDYN_WARDYND_IMAGE=mirror.example:5000/wardynd:0.6.5'
if ! run_install "${d}/bin" "${d}/home"; then fail "${t}" "install.sh failed: $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"
elif [ "$(head -1 "${h}/.env")" != '# Generated by install.sh for Wardyn v0.6.6, wardynd kept at 0.6.5. Safe to edit.' ]; then fail "${t}" "the header is: $(head -1 "${h}/.env")"
elif ! run_install "${d}/bin" "${d}/home" WARDYN_VERSION=v0.6.5; then fail "${t}" "refused the release it is running: $(grep -m1 -i downgrade "${d}/home/install.out")"
elif ! grep -qF "${h} (0.6.5)" "${d}/home/install.out"; then fail "${t}" "misreported: $(grep -m1 Upgrading "${d}/home/install.out")"
else pass "${t}"; fi
t="T20c once that wardynd is moved to the newer release, the older installer is refused"
d="${WORK}/t20c"; h="${d}/home/.wardyn"; upgrade_fixture "${d}" 'WARDYN_WARDYND_IMAGE=mirror.example:5000/wardynd:0.6.5'
run_install "${d}/bin" "${d}/home"; sed -i 's/wardynd:0.6.5$/wardynd:0.6.6/' "${h}/.env"
if run_install "${d}/bin" "${d}/home" WARDYN_VERSION=v0.6.5; then fail "${t}" "the downgrade went through"
elif ! grep -q 'is running 0.6.6 .*DOWNGRADE' "${d}/home/install.out"; then fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
else pass "${t}"; fi

echo
echo "passed=${#PASSED[@]} failed=${#FAILED[@]} skipped=${#SKIPPED[@]}"
if [ "${#FAILED[@]}" -gt 0 ]; then
  printf 'FAILED: %s\n' "${FAILED[@]}"
  exit 1
fi
exit 0
